// Copyright (c) 2023-present Mattermost, Inc. All Rights Reserved.
// See LICENSE.txt for license information.

package main

import (
	"context"
	"net/http"
	"os"
	"sync"

	root "github.com/mattermost/mattermost-plugin-metrics"

	"github.com/mattermost/mattermost/server/platform/services/pluginv2/sdk"
	"github.com/mattermost/mattermost/server/public/plugin"
)

func isPluginV2Mode() bool {
	return os.Getenv("MM_PLUGIN_MODE") != "" ||
		os.Getenv("MM_PLUGIN_SOCKET_PATH") != "" ||
		os.Getenv("MM_PLUGIN_TLS_DIR") != ""
}

// pluginV2Adapter wires the existing metrics Plugin to the native Plugin v2 Go SDK.
type pluginV2Adapter struct {
	sdk.BasePlugin

	plugin *Plugin

	mu  sync.Mutex
	api *gatewayAPI
}

func newPluginV2Adapter() *pluginV2Adapter {
	return &pluginV2Adapter{
		plugin: &Plugin{},
	}
}

func (a *pluginV2Adapter) ensureAPI() *gatewayAPI {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.api == nil {
		pluginID := a.PluginID()
		if pluginID == "" {
			pluginID = root.Manifest.Id
		}
		a.api = newGatewayAPI(a.Gateway(), pluginID, a.Logger())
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
	return a.plugin.OnDeactivate()
}

func (a *pluginV2Adapter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.plugin.ServeHTTP(&plugin.Context{}, w, r)
}

func (a *pluginV2Adapter) GenerateSupportData(_ context.Context) (*sdk.SupportDataResponse, error) {
	files, err := a.plugin.GenerateSupportData(&plugin.Context{})
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return &sdk.SupportDataResponse{}, nil
	}
	return &sdk.SupportDataResponse{
		Filename: files[0].Filename,
		Content:  files[0].Body,
	}, nil
}
