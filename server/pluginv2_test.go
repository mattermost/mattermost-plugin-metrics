// Copyright (c) 2023-present Mattermost, Inc. All Rights Reserved.
// See LICENSE.txt for license information.

package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	root "github.com/mattermost/mattermost-plugin-metrics"

	"github.com/mattermost/mattermost/server/public/model"
	"github.com/mattermost/mattermost/server/public/pluginv2"
	pb "github.com/mattermost/mattermost/server/public/pluginv2/proto/v2"
	sdktest "github.com/mattermost/mattermost/server/public/pluginv2/testing"
)

type mockMetricsGateway struct {
	*sdktest.FakeGateway
	admins map[string]bool
}

func (m *mockMetricsGateway) HasPermissionTo(_ context.Context, req *pb.HasPermissionToRequest) (*pb.PermissionResponse, error) {
	return &pb.PermissionResponse{Allowed: m.admins[req.GetUserId()]}, nil
}

func (m *mockMetricsGateway) GetPluginStatus(_ context.Context, req *pb.GetPluginStatusRequest) (*pb.PluginStatusResponse, error) {
	return &pb.PluginStatusResponse{
		PluginId: req.GetPluginId(),
		State:    int32(model.PluginStateRunning),
		IsActive: true,
	}, nil
}

func startMockMetricsGateway(t *testing.T, dbPath string) string {
	t.Helper()
	fg, err := sdktest.NewFakeGateway()
	require.NoError(t, err)
	t.Cleanup(func() { _ = fg.Close() })

	features, _ := json.Marshal(map[string]any{"Metrics": true})
	fg.SetPluginConfig(map[string]any{"dbpath": dbPath})
	fg.SiteConfig = &pb.SiteConfigResponse{SiteUrl: "https://mm.example.com"}
	fg.ServerVersion = "12.0.0"
	fg.License = &pb.LicenseResponse{Id: "lic-1", SkuShortName: "enterprise", FeaturesJson: features, Licensed: true}
	fg.ClusterNodes = []string{"app-node-1", "app-node-2"}

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	gs := grpc.NewServer()
	pb.RegisterCoreGatewayServiceServer(gs, &mockMetricsGateway{
		FakeGateway: fg,
		admins:      map[string]bool{"admin-1": true},
	})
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

	gwAddr := startMockMetricsGateway(t, filepath.Join(tmp, "tsdb"))
	udsPath := pluginv2.SocketPathForPlugin(tmp, "metrics")

	adapter := newPluginV2Adapter()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	readyCh := make(chan *pluginv2.Runtime, 1)
	errCh := make(chan error, 1)
	go func() {
		errCh <- pluginv2.Run(ctx, adapter,
			pluginv2.WithRunConfig(pluginv2.RunConfig{
				PluginID:     root.Manifest.Id,
				Mode:         pluginv2.ModeLocal,
				SocketPath:   udsPath,
				ProbeAddr:    "disabled",
				GatewayURL:   "http://" + gwAddr,
				DrainTimeout: 3 * time.Second,
				Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
				OnReady:      func(rt *pluginv2.Runtime) { readyCh <- rt },
			}),
		)
	}()

	select {
	case <-readyCh:
	case err := <-errCh:
		t.Fatalf("pluginv2.Run failed: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for plugin ready")
	}

	cli := pluginv2.NewUDSClient(udsPath)
	defer func() { _ = cli.Close() }()

	ready, err := cli.CheckReady(context.Background())
	require.NoError(t, err)
	require.True(t, ready)

	// 1. ClusterListNodes and GetPluginStatus work over Gateway v2 via SDK compat.
	nodes, err := adapter.ensureAPI().ListClusterNodes(context.Background())
	require.NoError(t, err)
	require.Equal(t, []string{"app-node-1", "app-node-2"}, nodes)

	status, appErr := adapter.ensureAPI().GetPluginStatus(callsPluginID)
	require.Nil(t, appErr)
	require.Equal(t, model.PluginStateRunning, status.State)

	// 2. ServeHTTP: 401 unauthenticated, 403 non-admin, 200 admin via Gateway HasPermissionTo.
	unauthResp, err := cli.ProxyHTTP(context.Background(), &pluginv2.HTTPProxyRequest{
		Method: http.MethodGet,
		Path:   "/tsdb/stats",
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusUnauthorized, unauthResp.StatusCode)

	forbResp, err := cli.ProxyHTTP(context.Background(), &pluginv2.HTTPProxyRequest{
		Method: http.MethodGet,
		Path:   "/tsdb/stats",
		UserID: "member-1",
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusForbidden, forbResp.StatusCode)

	okResp, err := cli.ProxyHTTP(context.Background(), &pluginv2.HTTPProxyRequest{
		Method: http.MethodGet,
		Path:   "/tsdb/stats",
		UserID: "admin-1",
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, okResp.StatusCode)

	// 3. GenerateSupportData dispatches cleanly over gRPC.
	_, err = cli.GenerateSupportData(context.Background())
	require.Error(t, err)
	require.Contains(t, err.Error(), "no dumps")

	// 4. OnShutdown must NOT call OnDeactivate (closeChan stays open until OnDeactivate).
	cancel()
	require.NoError(t, <-errCh)
	select {
	case <-adapter.plugin.closeChan:
		t.Fatal("OnShutdown must not call OnDeactivate")
	default:
	}

	require.NoError(t, adapter.OnDeactivate(context.Background()))
}
