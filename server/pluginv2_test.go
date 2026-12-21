// Copyright (c) 2023-present Mattermost, Inc. All Rights Reserved.
// See LICENSE.txt for license information.

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	root "github.com/mattermost/mattermost-plugin-metrics"

	"github.com/mattermost/mattermost/server/platform/services/pluginv2/sdk"
	pb "github.com/mattermost/mattermost/server/platform/services/pluginv2/sdk/proto/v2"
)

type mockMetricsGateway struct {
	pb.UnimplementedCoreGatewayServiceServer

	mu     sync.Mutex
	dbPath string
	kv     map[string][]byte
	nodes  []string
}

func newMockMetricsGateway(dbPath string) *mockMetricsGateway {
	return &mockMetricsGateway{
		dbPath: dbPath,
		kv:     make(map[string][]byte),
		nodes:  []string{"app-node-1", "app-node-2"},
	}
}

func (m *mockMetricsGateway) GetOwnPluginConfig(_ context.Context, _ *pb.GetOwnPluginConfigRequest) (*pb.GetOwnPluginConfigResponse, error) {
	raw, _ := json.Marshal(map[string]any{
		"dbpath": m.dbPath,
	})
	return &pb.GetOwnPluginConfigResponse{ConfigJson: raw}, nil
}

func (m *mockMetricsGateway) GetConfig(_ context.Context, _ *pb.EmptyRequest) (*pb.SiteConfigResponse, error) {
	return &pb.SiteConfigResponse{
		SiteUrl: "https://mm.example.com",
	}, nil
}

func (m *mockMetricsGateway) GetServerVersion(_ context.Context, _ *pb.EmptyRequest) (*pb.ServerVersionResponse, error) {
	return &pb.ServerVersionResponse{Version: "12.0.0"}, nil
}

func (m *mockMetricsGateway) GetLicense(_ context.Context, _ *pb.EmptyRequest) (*pb.LicenseResponse, error) {
	features, _ := json.Marshal(map[string]any{"Metrics": true})
	return &pb.LicenseResponse{
		Id:           "lic-1",
		SkuShortName: "enterprise",
		FeaturesJson: features,
		Licensed:     true,
	}, nil
}

func (m *mockMetricsGateway) ClusterListNodes(_ context.Context, _ *pb.EmptyRequest) (*pb.ClusterNodesResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return &pb.ClusterNodesResponse{NodeIds: append([]string(nil), m.nodes...)}, nil
}

func (m *mockMetricsGateway) KVGet(_ context.Context, req *pb.KVGetRequest) (*pb.KVGetResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.kv[req.GetKey()]
	return &pb.KVGetResponse{Value: v, Found: ok}, nil
}

func (m *mockMetricsGateway) KVSet(_ context.Context, req *pb.KVSetRequest) (*pb.EmptyResponse, error) {
	m.mu.Lock()
	cp := make([]byte, len(req.GetValue()))
	copy(cp, req.GetValue())
	m.kv[req.GetKey()] = cp
	m.mu.Unlock()
	return &pb.EmptyResponse{}, nil
}

func (m *mockMetricsGateway) KVCompareAndSet(_ context.Context, req *pb.KVCompareAndSetRequest) (*pb.KVCompareAndSetResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, exists := m.kv[req.GetKey()]
	if !req.GetHasOldValue() {
		if exists {
			return &pb.KVCompareAndSetResponse{Swapped: false}, nil
		}
	} else if !exists || !bytes.Equal(cur, req.GetOldValue()) {
		return &pb.KVCompareAndSetResponse{Swapped: false}, nil
	}
	if req.GetDeleteOnMatch() {
		delete(m.kv, req.GetKey())
	} else {
		cp := make([]byte, len(req.GetNewValue()))
		copy(cp, req.GetNewValue())
		m.kv[req.GetKey()] = cp
	}
	return &pb.KVCompareAndSetResponse{Swapped: true}, nil
}

func (m *mockMetricsGateway) KVDelete(_ context.Context, req *pb.KVDeleteRequest) (*pb.EmptyResponse, error) {
	m.mu.Lock()
	delete(m.kv, req.GetKey())
	m.mu.Unlock()
	return &pb.EmptyResponse{}, nil
}

func (m *mockMetricsGateway) KVList(_ context.Context, _ *pb.KVListRequest) (*pb.KVListResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	keys := make([]string, 0, len(m.kv))
	for k := range m.kv {
		keys = append(keys, k)
	}
	return &pb.KVListResponse{Keys: keys}, nil
}

func startMockMetricsGateway(t *testing.T, gw *mockMetricsGateway) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	gs := grpc.NewServer()
	pb.RegisterCoreGatewayServiceServer(gs, gw)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(func() {
		gs.Stop()
		_ = lis.Close()
	})
	return lis.Addr().String()
}

func TestPluginV2_Startup_ClusterListNodes_HTTP_And_SupportData(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("MM_PLUGIN_LOCAL_FILESTORE_DIR", filepath.Join(tmp, "filestore"))

	gw := newMockMetricsGateway(filepath.Join(tmp, "tsdb"))
	gwAddr := startMockMetricsGateway(t, gw)
	udsPath := sdk.SocketPathForPlugin(tmp, "metrics")

	adapter := newPluginV2Adapter()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	readyCh := make(chan *sdk.Runtime, 1)
	errCh := make(chan error, 1)
	go func() {
		errCh <- sdk.Run(ctx, adapter,
			sdk.WithRunConfig(sdk.RunConfig{
				PluginID:     root.Manifest.Id,
				Mode:         sdk.ModeLocal,
				SocketPath:   udsPath,
				ProbeAddr:    "disabled",
				GatewayURL:   "http://" + gwAddr,
				DrainTimeout: 3 * time.Second,
				Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
				OnReady:      func(rt *sdk.Runtime) { readyCh <- rt },
			}),
		)
	}()

	select {
	case <-readyCh:
	case err := <-errCh:
		t.Fatalf("sdk.Run failed: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for plugin ready")
	}

	cli := sdk.NewUDSClient(udsPath)
	defer func() { _ = cli.Close() }()

	ready, err := cli.CheckReady(context.Background())
	require.NoError(t, err)
	require.True(t, ready)

	// 1. ClusterListNodes works over Gateway v2 with database_tier=none.
	nodes, err := adapter.ensureAPI().ListClusterNodes(context.Background())
	require.NoError(t, err)
	require.Equal(t, []string{"app-node-1", "app-node-2"}, nodes)

	// 2. ServeHTTP unauthorized without Mattermost-User-Id -> 401.
	unauthResp, err := cli.ProxyHTTP(context.Background(), &sdk.HTTPProxyRequest{
		Method: http.MethodGet,
		Path:   "/tsdb/stats",
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusUnauthorized, unauthResp.StatusCode)

	// 3. ServeHTTP with user ID hits HasPermissionTo gap -> 403 fail-closed and recorded.
	forbResp, err := cli.ProxyHTTP(context.Background(), &sdk.HTTPProxyRequest{
		Method: http.MethodGet,
		Path:   "/tsdb/stats",
		UserID: "admin-1",
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusForbidden, forbResp.StatusCode)

	missing := adapter.ensureAPI().MissingRPCs()
	require.GreaterOrEqual(t, missing["HasPermissionTo"], int64(1))
	require.GreaterOrEqual(t, missing["GetUnsanitizedConfig"], int64(1))

	// 4. GenerateSupportData hook dispatches cleanly over gRPC (returns expected error when no dumps exist).
	_, err = cli.GenerateSupportData(context.Background())
	require.Error(t, err)
	require.Contains(t, err.Error(), "no dumps")

	cancel()
	require.NoError(t, <-errCh)
}
