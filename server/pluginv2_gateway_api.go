// Copyright (c) 2023-present Mattermost, Inc. All Rights Reserved.
// See LICENSE.txt for license information.

package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/mattermost/mattermost/server/platform/services/pluginv2/sdk"
	"github.com/mattermost/mattermost/server/public/model"
	"github.com/mattermost/mattermost/server/public/plugin"
)

const gatewayRPCTimeout = 10 * time.Second

// ErrMissingV2RPC is returned when a v1 plugin.API method has no CoreGatewayService v2 RPC.
var ErrMissingV2RPC = errors.New("pluginv2: missing CoreGatewayService v2 RPC")

// gatewayAPI adapts *sdk.GatewayClient to Mattermost's plugin.API interface so
// existing metrics business logic runs unmodified on Plugin v2 with database_tier=none.
type gatewayAPI struct {
	plugin.API

	client          *sdk.GatewayClient
	pluginID        string
	logger          *slog.Logger
	localFileDir    string

	mu          sync.Mutex
	missingRPCs map[string]int64
}

func newGatewayAPI(client *sdk.GatewayClient, pluginID string, logger *slog.Logger) *gatewayAPI {
	if logger == nil {
		logger = slog.Default()
	}
	localDir := os.Getenv("MM_PLUGIN_LOCAL_FILESTORE_DIR")
	if localDir == "" {
		localDir = filepath.Join(os.TempDir(), "mattermost-plugin-metrics-filestore")
	}
	return &gatewayAPI{
		client:       client,
		pluginID:     pluginID,
		logger:       logger,
		localFileDir: localDir,
		missingRPCs:  make(map[string]int64),
	}
}

func (g *gatewayAPI) recordMissing(method string) {
	g.mu.Lock()
	g.missingRPCs[method]++
	g.mu.Unlock()
}

// MissingRPCs returns a snapshot of v1 plugin.API calls that lack a Gateway v2 RPC.
func (g *gatewayAPI) MissingRPCs() map[string]int64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make(map[string]int64, len(g.missingRPCs))
	for k, v := range g.missingRPCs {
		out[k] = v
	}
	return out
}

func (g *gatewayAPI) rpcCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), gatewayRPCTimeout)
}

func appErr(where string, err error) *model.AppError {
	if err == nil {
		return nil
	}
	return model.NewAppError(where, "pluginv2.gateway.error", nil, err.Error(), http.StatusInternalServerError)
}

// --- Configuration & System ---

func (g *gatewayAPI) LoadPluginConfiguration(dest any) error {
	ctx, cancel := g.rpcCtx()
	defer cancel()

	cfgMap, err := g.client.GetOwnPluginConfig(ctx, g.pluginID)
	if err != nil {
		return err
	}
	if len(cfgMap) == 0 {
		return nil
	}
	raw, err := json.Marshal(cfgMap)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, dest)
}

func (g *gatewayAPI) GetConfig() *model.Config {
	ctx, cancel := g.rpcCtx()
	defer cancel()

	cfg := &model.Config{}
	cfg.SetDefaults()
	cfg.FileSettings.DriverName = model.NewString(model.ImageDriverLocal)
	cfg.FileSettings.Directory = model.NewString(g.localFileDir)
	cfg.ClusterSettings.Enable = model.NewBool(false)
	cfg.MetricsSettings.Enable = model.NewBool(true)

	sc, err := g.client.GetConfig(ctx)
	if err == nil && sc != nil {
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

func (g *gatewayAPI) GetUnsanitizedConfig() *model.Config {
	// GAP (by design): GetUnsanitizedConfig is intentionally absent in Plugin v2
	// so Core secret config (FileSettings.AmazonS3SecretAccessKey, SqlSettings.DataSource)
	// cannot leak to plugins. Record the gap and return sanitized config.
	g.recordMissing("GetUnsanitizedConfig")
	return g.GetConfig()
}

func (g *gatewayAPI) SaveConfig(_ *model.Config) *model.AppError {
	// GAP: CoreGatewayService v2 only supports SavePluginConfig, not mutating Core server config.
	g.recordMissing("SaveConfig")
	return appErr("gatewayAPI.SaveConfig", ErrMissingV2RPC)
}

func (g *gatewayAPI) GetLicense() *model.License {
	ctx, cancel := g.rpcCtx()
	defer cancel()

	lic, err := g.client.GetLicense(ctx)
	if err != nil || lic == nil || !lic.Licensed {
		return nil
	}
	out := &model.License{
		Id:           lic.ID,
		SkuShortName: lic.SkuShortName,
		Features:     &model.Features{},
	}
	if len(lic.FeaturesJSON) > 0 {
		_ = json.Unmarshal(lic.FeaturesJSON, out.Features)
	}
	return out
}

func (g *gatewayAPI) GetServerVersion() string {
	ctx, cancel := g.rpcCtx()
	defer cancel()

	ver, err := g.client.GetServerVersion(ctx)
	if err != nil {
		return ""
	}
	return ver
}

func (g *gatewayAPI) GetPluginStatus(_ string) (*model.PluginStatus, *model.AppError) {
	// GAP: CoreGatewayService v2 does not expose GetPluginStatus (used to discover Calls targets).
	g.recordMissing("GetPluginStatus")
	return nil, appErr("gatewayAPI.GetPluginStatus", ErrMissingV2RPC)
}

func (g *gatewayAPI) HasPermissionTo(_ string, _ *model.Permission) bool {
	// GAP: CoreGatewayService v2 exposes HasPermissionToChannel and HasPermissionToTeam,
	// but not system-level HasPermissionTo (used by /tsdb/* and /jobs/* for PermissionManageSystem).
	// Fail closed and record the gap.
	g.recordMissing("HasPermissionTo")
	return false
}

// --- Cluster Discovery (Plugin v2 native replacement for ClusterDiscovery SQL) ---

func (g *gatewayAPI) ListClusterNodes(ctx context.Context) ([]string, error) {
	return g.client.ClusterListNodes(ctx)
}

// --- KV Store ---

func (g *gatewayAPI) KVGet(key string) ([]byte, *model.AppError) {
	ctx, cancel := g.rpcCtx()
	defer cancel()

	val, found, err := g.client.KVGet(ctx, key)
	if err != nil {
		return nil, appErr("gatewayAPI.KVGet", err)
	}
	if !found {
		return nil, nil
	}
	return val, nil
}

func (g *gatewayAPI) KVSet(key string, value []byte) *model.AppError {
	ctx, cancel := g.rpcCtx()
	defer cancel()

	return appErr("gatewayAPI.KVSet", g.client.KVSet(ctx, key, value, 0))
}

func (g *gatewayAPI) KVDelete(key string) *model.AppError {
	ctx, cancel := g.rpcCtx()
	defer cancel()

	return appErr("gatewayAPI.KVDelete", g.client.KVDelete(ctx, key))
}

func (g *gatewayAPI) KVList(page, count int) ([]string, *model.AppError) {
	ctx, cancel := g.rpcCtx()
	defer cancel()

	keys, err := g.client.KVList(ctx, "", page, count)
	if err != nil {
		return nil, appErr("gatewayAPI.KVList", err)
	}
	return keys, nil
}

func (g *gatewayAPI) KVSetWithOptions(key string, value []byte, options model.PluginKVSetOptions) (bool, *model.AppError) {
	ctx, cancel := g.rpcCtx()
	defer cancel()

	if options.Atomic {
		ok, err := g.client.KVCompareAndSet(ctx, &sdk.KVCompareAndSetRequest{
			Key:           key,
			HasOldValue:   options.OldValue != nil,
			OldValue:      options.OldValue,
			DeleteOnMatch: value == nil,
			NewValue:      value,
			TTLSeconds:    options.ExpireInSeconds,
		})
		if err != nil {
			return false, appErr("gatewayAPI.KVSetWithOptions", err)
		}
		return ok, nil
	}

	if value == nil {
		if err := g.client.KVDelete(ctx, key); err != nil {
			return false, appErr("gatewayAPI.KVSetWithOptions", err)
		}
		return true, nil
	}
	if err := g.client.KVSet(ctx, key, value, options.ExpireInSeconds); err != nil {
		return false, appErr("gatewayAPI.KVSetWithOptions", err)
	}
	return true, nil
}

// --- Local Logging ---

func (g *gatewayAPI) LogDebug(msg string, keyValuePairs ...any) { g.logger.Debug(msg, keyValuePairs...) }
func (g *gatewayAPI) LogInfo(msg string, keyValuePairs ...any)  { g.logger.Info(msg, keyValuePairs...) }
func (g *gatewayAPI) LogWarn(msg string, keyValuePairs ...any)  { g.logger.Warn(msg, keyValuePairs...) }
func (g *gatewayAPI) LogError(msg string, keyValuePairs ...any) { g.logger.Error(msg, keyValuePairs...) }
