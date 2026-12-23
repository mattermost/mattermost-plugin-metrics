// Copyright (c) 2023-present Mattermost, Inc. All Rights Reserved.
// See LICENSE.txt for license information.

package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"time"

	root "github.com/mattermost/mattermost-plugin-metrics"

	"github.com/mattermost/mattermost/server/public/model"
	"github.com/mattermost/mattermost/server/public/plugin"
	"github.com/mattermost/mattermost/server/public/pluginv2"
	"github.com/mattermost/mattermost/server/public/pluginv2/compat"
)

func isPluginV2Mode() bool {
	return os.Getenv("MM_PLUGIN_MODE") != "" ||
		os.Getenv("MM_PLUGIN_SOCKET_PATH") != "" ||
		os.Getenv("MM_PLUGIN_TLS_DIR") != ""
}

// pluginV2Adapter wires the existing metrics Plugin to the native Plugin v2 Go SDK.
type pluginV2Adapter struct {
	pluginv2.BasePlugin

	plugin *Plugin

	mu  sync.Mutex
	api *compatPluginAPI
}

func newPluginV2Adapter() *pluginV2Adapter {
	return &pluginV2Adapter{
		plugin: &Plugin{},
	}
}

func (a *pluginV2Adapter) ensureAPI() *compatPluginAPI {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.api == nil {
		pluginID := a.PluginID()
		if pluginID == "" {
			pluginID = root.Manifest.Id
		}
		logger := a.Logger()
		if logger == nil {
			logger = slog.Default()
		}
		localDir := os.Getenv("MM_PLUGIN_LOCAL_FILESTORE_DIR")
		if localDir == "" {
			localDir = filepath.Join(os.TempDir(), "mattermost-plugin-metrics-filestore")
		}
		a.api = &compatPluginAPI{
			compat:       compat.New(a.Gateway()),
			pluginID:     pluginID,
			logger:       logger,
			localFileDir: localDir,
		}
		if host := remoteCoreHost(); host != "" {
			a.plugin.coreNodes = resolveCoreNodes(host)
			// The root filesystem of a plugin pod is read-only.
			a.plugin.dataDir = localDir
		}
		a.plugin.SetAPI(a.api)
	}
	return a.api
}

func (a *pluginV2Adapter) OnConfigurationChange(_ context.Context) error {
	a.ensureAPI()
	return a.plugin.OnConfigurationChange()
}

func (a *pluginV2Adapter) OnActivate(_ context.Context) error {
	a.ensureAPI()
	return a.plugin.OnActivate()
}

func (a *pluginV2Adapter) OnDeactivate(_ context.Context) error {
	return a.plugin.OnDeactivate()
}

func (a *pluginV2Adapter) OnShutdown(_ context.Context) error {
	// SIGTERM/SIGINT is a process restart or rolling update, never a plugin deactivation.
	return nil
}

func (a *pluginV2Adapter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.plugin.ServeHTTP(&plugin.Context{}, w, r)
}

func (a *pluginV2Adapter) GenerateSupportData(_ context.Context) (*pluginv2.SupportDataResponse, error) {
	files, err := a.plugin.GenerateSupportData(&plugin.Context{})
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return &pluginv2.SupportDataResponse{}, nil
	}
	return &pluginv2.SupportDataResponse{
		Filename: files[0].Filename,
		Content:  files[0].Body,
	}, nil
}

// compatPluginAPI bridges the SDK's compat.API to Mattermost's v1 plugin.API interface
// so the metrics plugin's business logic runs unmodified on Plugin v2.
type compatPluginAPI struct {
	plugin.API

	compat       *compat.API
	pluginID     string
	logger       *slog.Logger
	localFileDir string
}

func (g *compatPluginAPI) rpcCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), compat.DefaultTimeout)
}

func appErr(where string, err error) *model.AppError {
	if err == nil {
		return nil
	}
	return model.NewAppError(where, "pluginv2.gateway.error", nil, err.Error(), http.StatusInternalServerError)
}

func (g *compatPluginAPI) LoadPluginConfiguration(dest any) error {
	ctx, cancel := g.rpcCtx()
	defer cancel()

	cfgMap, err := g.compat.Gateway().GetOwnPluginConfig(ctx, g.pluginID)
	if err != nil || len(cfgMap) == 0 {
		return err
	}
	raw, err := json.Marshal(cfgMap)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, dest)
}

func (g *compatPluginAPI) GetConfig() *model.Config {
	cfg := &model.Config{}
	cfg.SetDefaults()
	cfg.FileSettings.DriverName = model.NewString(model.ImageDriverLocal)
	cfg.FileSettings.Directory = model.NewString(g.localFileDir)
	cfg.ClusterSettings.Enable = model.NewBool(false)
	cfg.MetricsSettings.Enable = model.NewBool(true)
	if host := remoteCoreHost(); host != "" {
		cfg.MetricsSettings.ListenAddress = model.NewString(net.JoinHostPort(host, coreMetricsPort))
	}

	if sc, err := g.compat.GetConfig(); err == nil && sc != nil {
		if sc.SiteURL != "" {
			cfg.ServiceSettings.SiteURL = model.NewString(sc.SiteURL)
		}
		if sc.MaxFileSize > 0 {
			cfg.FileSettings.MaxFileSize = model.NewInt64(sc.MaxFileSize)
		}
		cfg.FileSettings.EnableFileAttachments = model.NewBool(sc.EnableFileAttachments)
	}
	return cfg
}

// coreMetricsPort is the metrics port that the Operator sets on every Core pod.
const coreMetricsPort = "8067"

// remoteCoreHost returns the DNS name of the Core pods, or "" when the plugin runs on the Core
// host. The Operator's gateway Service is headless, so the name resolves to every Core pod.
func remoteCoreHost() string {
	if os.Getenv("MM_PLUGIN_MODE") != pluginv2.ModeMTLS {
		return ""
	}
	u, err := url.Parse(os.Getenv("MM_CORE_GATEWAY_URL"))
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// resolveCoreNodes returns a function that lists the addresses behind host. Core's
// ClusterListNodes returns opaque IDs, which cannot be scraped.
func resolveCoreNodes(host string) func() ([]*model.ClusterDiscovery, error) {
	return func() ([]*model.ClusterDiscovery, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		addrs, err := net.DefaultResolver.LookupHost(ctx, host)
		if err != nil {
			return nil, err
		}
		nodes := make([]*model.ClusterDiscovery, 0, len(addrs))
		for _, addr := range addrs {
			nodes = append(nodes, &model.ClusterDiscovery{Id: addr, Hostname: addr})
		}
		return nodes, nil
	}
}

func (g *compatPluginAPI) GetBundlePath() (string, error) {
	// The Operator sets MM_PLUGIN_BUNDLE_DIR for a native plugin with a mounted bundle.
	for _, name := range []string{"MM_PLUGIN_BUNDLE_DIR", "PLUGIN_BUNDLE_DIR"} {
		if dir := os.Getenv(name); dir != "" {
			return dir, nil
		}
	}
	return os.Getwd()
}

func (g *compatPluginAPI) GetTelemetryId() string {
	ctx, cancel := g.rpcCtx()
	defer cancel()
	id, err := g.compat.Gateway().GetDiagnosticId(ctx)
	if err != nil {
		g.logger.Warn("GetDiagnosticId failed", "error", err)
	}
	return id
}

func (g *compatPluginAPI) GetUnsanitizedConfig() *model.Config {
	return g.GetConfig()
}

func (g *compatPluginAPI) SaveConfig(_ *model.Config) *model.AppError {
	return appErr("compatPluginAPI.SaveConfig", errors.New("SaveConfig is not supported in Plugin v2"))
}

func (g *compatPluginAPI) GetLicense() *model.License {
	ctx, cancel := g.rpcCtx()
	defer cancel()

	lic, err := g.compat.Gateway().GetLicense(ctx)
	if err != nil || lic == nil || !lic.Licensed {
		return nil
	}
	out := &model.License{
		Id:           lic.ID,
		SkuShortName: lic.SkuShortName,
		Customer:     &model.Customer{}, // GeneratePacketMetadata reads it without a nil check.
		Features:     &model.Features{},
	}
	if len(lic.FeaturesJSON) > 0 {
		_ = json.Unmarshal(lic.FeaturesJSON, out.Features)
	}
	return out
}

func (g *compatPluginAPI) GetServerVersion() string {
	ver, err := g.compat.GetServerVersion()
	if err != nil {
		return ""
	}
	return ver
}

func (g *compatPluginAPI) GetPluginStatus(pluginID string) (*model.PluginStatus, *model.AppError) {
	st, err := g.compat.GetPluginStatus(pluginID)
	if err != nil {
		return nil, appErr("compatPluginAPI.GetPluginStatus", err)
	}
	return &model.PluginStatus{
		PluginId:  st.PluginID,
		Name:      st.Name,
		Version:   st.Version,
		State:     int(st.State),
		ClusterId: st.ClusterID,
	}, nil
}

func (g *compatPluginAPI) HasPermissionTo(userID string, permission *model.Permission) bool {
	if permission == nil {
		return false
	}
	allowed, err := g.compat.HasPermissionTo(userID, permission.Id)
	return err == nil && allowed
}

func (g *compatPluginAPI) ListClusterNodes(ctx context.Context) ([]string, error) {
	return g.compat.Gateway().ClusterListNodes(ctx)
}

func (g *compatPluginAPI) KVGet(key string) ([]byte, *model.AppError) {
	val, err := g.compat.KVGet(key)
	if err != nil {
		return nil, appErr("compatPluginAPI.KVGet", err)
	}
	return val, nil
}

func (g *compatPluginAPI) KVSet(key string, value []byte) *model.AppError {
	return appErr("compatPluginAPI.KVSet", g.compat.KVSet(key, value))
}

func (g *compatPluginAPI) KVDelete(key string) *model.AppError {
	ctx, cancel := g.rpcCtx()
	defer cancel()
	return appErr("compatPluginAPI.KVDelete", g.compat.Gateway().KVDelete(ctx, key))
}

func (g *compatPluginAPI) KVList(page, count int) ([]string, *model.AppError) {
	ctx, cancel := g.rpcCtx()
	defer cancel()
	keys, err := g.compat.Gateway().KVList(ctx, "", page, count)
	if err != nil {
		return nil, appErr("compatPluginAPI.KVList", err)
	}
	return keys, nil
}

func (g *compatPluginAPI) KVSetWithOptions(key string, value []byte, options model.PluginKVSetOptions) (bool, *model.AppError) {
	ctx, cancel := g.rpcCtx()
	defer cancel()

	if options.Atomic {
		ok, err := g.compat.Gateway().KVCompareAndSet(ctx, &pluginv2.KVCompareAndSetRequest{
			Key:           key,
			HasOldValue:   options.OldValue != nil,
			OldValue:      options.OldValue,
			DeleteOnMatch: value == nil,
			NewValue:      value,
			TTLSeconds:    options.ExpireInSeconds,
		})
		if err != nil {
			return false, appErr("compatPluginAPI.KVSetWithOptions", err)
		}
		return ok, nil
	}

	if value == nil {
		if err := g.compat.Gateway().KVDelete(ctx, key); err != nil {
			return false, appErr("compatPluginAPI.KVSetWithOptions", err)
		}
		return true, nil
	}
	if err := g.compat.Gateway().KVSet(ctx, key, value, options.ExpireInSeconds); err != nil {
		return false, appErr("compatPluginAPI.KVSetWithOptions", err)
	}
	return true, nil
}

func (g *compatPluginAPI) LogDebug(msg string, keyValuePairs ...any) {
	g.logger.Debug(msg, keyValuePairs...)
}
func (g *compatPluginAPI) LogInfo(msg string, keyValuePairs ...any) {
	g.logger.Info(msg, keyValuePairs...)
}
func (g *compatPluginAPI) LogWarn(msg string, keyValuePairs ...any) {
	g.logger.Warn(msg, keyValuePairs...)
}
func (g *compatPluginAPI) LogError(msg string, keyValuePairs ...any) {
	g.logger.Error(msg, keyValuePairs...)
}
