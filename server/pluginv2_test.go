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
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	promModel "github.com/prometheus/common/model"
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

func (m *mockMetricsGateway) GetDiagnosticId(context.Context, *pb.EmptyRequest) (*pb.DiagnosticIdResponse, error) {
	return &pb.DiagnosticIdResponse{DiagnosticId: "diagnosticidaaaaaaaaaaaaaa"}, nil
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
	fg.License = &pb.LicenseResponse{Id: "licenseidaaaaaaaaaaaaaaaaa", SkuShortName: "enterprise", FeaturesJson: features, Licensed: true}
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

// startPluginV2 activates a plugin and stops it when the test ends.
func startPluginV2(t *testing.T, dbPath string) *pluginV2Adapter {
	t.Helper()
	adapter, _ := runPluginV2(t, dbPath)
	return adapter
}

// runPluginV2 activates a plugin and returns a function that stops it like SIGTERM. The job scheduler is one per process, so only the first
// activated plugin can use it; keep tests that need it above.
func runPluginV2(t *testing.T, dbPath string) (*pluginV2Adapter, func() error) {
	t.Helper()
	gwAddr := startMockMetricsGateway(t, dbPath)
	adapter := newPluginV2Adapter()
	ctx, cancel := context.WithCancel(context.Background())
	readyCh := make(chan struct{})
	errCh := make(chan error, 1)
	go func() {
		errCh <- pluginv2.Run(ctx, adapter, pluginv2.WithRunConfig(pluginv2.RunConfig{
			PluginID:     root.Manifest.Id,
			Mode:         pluginv2.ModeLocal,
			SocketPath:   pluginv2.SocketPathForPlugin(t.TempDir(), "metrics"),
			ProbeAddr:    "disabled",
			GatewayURL:   "http://" + gwAddr,
			DrainTimeout: 3 * time.Second,
			Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
			OnReady:      func(*pluginv2.Runtime) { close(readyCh) },
		}))
	}()
	select {
	case <-readyCh:
	case err := <-errCh:
		cancel()
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		cancel()
		require.Fail(t, "timed out waiting for the plugin")
	}
	stop := sync.OnceValue(func() error {
		cancel()
		return <-errCh
	})
	t.Cleanup(func() {
		require.NoError(t, stop())
		require.NoError(t, adapter.OnDeactivate(context.Background()))
	})
	return adapter, stop
}

func TestPluginV2_CreateDump(t *testing.T) {
	bundleDir, err := filepath.Abs("..")
	require.NoError(t, err)

	for name, tc := range map[string]struct {
		pod bool
	}{
		"on the Core host": {pod: false},
		"in a pod":         {pod: true},
	} {
		t.Run(name, func(t *testing.T) {
			cwd, dataDir := t.TempDir(), t.TempDir()
			t.Chdir(cwd)
			t.Setenv("MM_PLUGIN_LOCAL_FILESTORE_DIR", dataDir)
			t.Setenv("MM_PLUGIN_BUNDLE_DIR", bundleDir)
			if tc.pod {
				t.Setenv("MM_PLUGIN_MODE", pluginv2.ModeMTLS)
				t.Setenv("MM_CORE_GATEWAY_URL", "https://localhost:8443")
			}

			adapter := startPluginV2(t, filepath.Join(PluginName, tsdbDirName))

			remoteDir := filepath.Join(pluginDataDir, PluginName, tsdbDirName)
			require.NoError(t, os.MkdirAll(filepath.Join(dataDir, remoteDir, "block"), 0o700))
			dump, err := adapter.plugin.createDump(context.Background(), "dump-1", time.Now().Add(-time.Hour), time.Now(), remoteDir)
			require.NoError(t, err)
			require.Equal(t, filepath.Join(pluginDataDir, PluginName, "dump", "dump-1", zipFileName), dump.Path)
			require.FileExists(t, filepath.Join(dataDir, dump.Path))

			localBase := cwd
			if tc.pod {
				localBase = dataDir
				entries, err := os.ReadDir(cwd)
				require.NoError(t, err)
				require.Empty(t, entries, "a pod must not write to its read-only working directory")
			}
			require.DirExists(t, filepath.Join(localBase, PluginName, tsdbDirName))
		})
	}
}

func TestPluginV2_ScrapeTargets(t *testing.T) {
	targets := func(t *testing.T, p *Plugin, nodes []*model.ClusterDiscovery) []string {
		t.Helper()
		groups, err := p.generateTargetGroup(p.API.GetConfig(), nodes)
		require.NoError(t, err)
		var out []string
		for _, target := range groups["prometheus"][0].Targets {
			if target[promModel.JobLabel] == "" {
				out = append(out, string(target[promModel.AddressLabel]))
			}
		}
		return out
	}

	t.Run("in a pod it scrapes every Core pod", func(t *testing.T) {
		t.Setenv("MM_PLUGIN_MODE", pluginv2.ModeMTLS)
		t.Setenv("MM_CORE_GATEWAY_URL", "https://127.0.0.1:8443")
		t.Setenv("MM_PLUGIN_LOCAL_FILESTORE_DIR", t.TempDir())
		p := startPluginV2(t, "tsdb").plugin

		require.Equal(t, []string{"127.0.0.1:8067"}, targets(t, p, nil))

		require.NotNil(t, p.coreNodes)
		nodes, err := p.coreNodes()
		require.NoError(t, err)
		require.Len(t, nodes, 1)
		require.Equal(t, "127.0.0.1", nodes[0].Hostname)

		require.Equal(t, []string{"10.0.0.1:8067", "10.0.0.2:8067"},
			targets(t, p, []*model.ClusterDiscovery{{Hostname: "10.0.0.1"}, {Hostname: "10.0.0.2"}}))
	})

	t.Run("on the Core host it scrapes its own node", func(t *testing.T) {
		t.Setenv("MM_PLUGIN_LOCAL_FILESTORE_DIR", t.TempDir())
		p := startPluginV2(t, filepath.Join(t.TempDir(), "tsdb")).plugin
		require.Nil(t, p.coreNodes)
		require.Equal(t, []string{"localhost:8067"}, targets(t, p, nil))
	})
}
