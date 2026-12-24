// Copyright (c) 2023-present Mattermost, Inc. All Rights Reserved.
// See LICENSE.txt for license information.

package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"sync"
	"time"

	"github.com/alecthomas/units"
	"github.com/go-kit/log"
	"github.com/jmoiron/sqlx"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/config"
	"github.com/prometheus/prometheus/discovery/targetgroup"
	"github.com/prometheus/prometheus/scrape"
	"github.com/prometheus/prometheus/tsdb"

	root "github.com/mattermost/mattermost-plugin-metrics"

	mmModel "github.com/mattermost/mattermost/server/public/model"
	"github.com/mattermost/mattermost/server/public/plugin"
	"github.com/mattermost/mattermost/server/public/pluginapi"
	"github.com/mattermost/mattermost/server/public/pluginapi/cluster"
	"github.com/mattermost/mattermost/server/v8/platform/shared/filestore"
)

// Plugin implements the interface expected by the Mattermost server to communicate between the server and plugin processes.
type Plugin struct {
	plugin.MattermostPlugin

	client *pluginapi.Client

	// configurationLock synchronizes access to the configuration.
	configurationLock sync.RWMutex

	// tsdbLock using mutual access to perform actions on tsdb.
	tsdbLock sync.RWMutex

	// singletonLock using mutually exclusive lock to run a single instance of the plugin
	singletonLock         *cluster.Mutex
	singletonLockAcquired bool

	// configuration is the active plugin configuration. Consult getConfiguration and
	// setConfiguration for usage.
	configuration *configuration

	// the local tsdb to be used for head block
	db *tsdb.DB

	// filestore is being used long storage of the immutable blocks
	fileBackend filestore.FileBackend

	// syncLock keeps the periodic sync and the upload on shutdown apart.
	syncLock sync.Mutex

	closeChan chan bool
	waitGroup sync.WaitGroup

	logger log.Logger

	handler *handler

	scheduler *cluster.JobOnceScheduler

	// coreNodes lists the Core nodes to scrape on Plugin v2. It is nil on v1.
	coreNodes func() ([]*mmModel.ClusterDiscovery, error)

	// dataDir is the base of relative local paths. Empty means the working directory.
	dataDir string
}

func (p *Plugin) localPath(path string) string {
	if filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(p.dataDir, path)
}

func (p *Plugin) OnActivate() error {
	if err := p.loadConfig(); err != nil {
		return fmt.Errorf("could not load plugin config: %w", err)
	}

	p.client = pluginapi.NewClient(p.API, p.Driver)
	p.logger = &metricsLogger{api: p.API}

	p.handler = newHandler(p)

	fileSettings := &p.API.GetUnsanitizedConfig().FileSettings
	fileSettings.SetDefaults(false) // some fields are nil, we should set those to default

	// since this is true by default, and it will be true if it's actually false.
	// see the discussion here: https://community.mattermost.com/core/pl/abd58h1majrx8y4xc9qrhtia9h
	if p.API.GetConfig().FileSettings.AmazonS3SSL == nil {
		fileSettings.AmazonS3SSL = new(false)
	}

	fileBackendSettings := filestore.NewFileBackendSettingsFromConfig(fileSettings, false, true)
	backend, err := filestore.NewFileBackend(fileBackendSettings)
	if err != nil {
		return fmt.Errorf("failed to initialize filebackend: %w", err)
	}
	p.fileBackend = backend

	p.closeChan = make(chan bool)
	p.waitGroup = sync.WaitGroup{}

	p.scheduler = cluster.GetJobOnceScheduler(p.API)
	p.scheduler.SetCallback(p.JobCallback)
	p.scheduler.Start()

	// we are using a mutually exclusive lock to run a single instance of this plugin
	// we don't really need to collect metrics twice: although TSDB will take care
	// of overlapped blocks, it will increase the disk writes to the remote or local
	// disk.
	if p.isHA() {
		var err2 error
		p.singletonLock, err2 = cluster.NewMutex(p.API, root.Manifest.Id)
		if err2 != nil {
			return err2
		}

		// the constant '20' is determined by healthcheck of the plugin which is 30 seconds.
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		err = p.singletonLock.LockWithContext(ctx)
		if err != nil && errors.Is(err, context.DeadlineExceeded) {
			p.API.LogDebug("Another instance of the plugin is running in another node with scraping mode. Skipping this one.")
			return nil
		} else if err != nil {
			return err
		}
		p.singletonLockAcquired = true
	}

	// The metrics plugin is dependent on the metrics endpoint being expoesed, so we need to ensure it is enabled.
	if cfg := p.API.GetUnsanitizedConfig(); cfg.MetricsSettings.Enable == nil || !*cfg.MetricsSettings.Enable {
		if lic := p.API.GetLicense(); lic != nil && *lic.Features.Metrics {
			p.API.LogInfo("Enabling metrics...")
			cfg.MetricsSettings.Enable = new(true)
			if err2 := p.API.SaveConfig(cfg); err2 != nil {
				return fmt.Errorf("failed to save config: %w", err2)
			}
		}
	}

	p.closeChan = make(chan bool)
	p.waitGroup = sync.WaitGroup{}

	// initiate local tsdb
	p.tsdbLock.Lock()
	defer p.tsdbLock.Unlock()
	p.db, err = tsdb.Open(p.localPath(*p.configuration.DBPath), p.logger, nil, &tsdb.Options{
		RetentionDuration:              int64(localRetentionDays / time.Millisecond),
		AllowOverlappingCompaction:     *p.configuration.AllowOverlappingCompaction,
		EnableMemorySnapshotOnShutdown: *p.configuration.EnableMemorySnapshotOnShutdown,
	}, nil)
	if err != nil {
		return fmt.Errorf("could not open target tsdb: %w", err)
	}

	manager := scrape.NewManager(nil, p.logger, p.db)
	syncCh := make(chan map[string][]*targetgroup.Group)

	// we start the manager first, then apply the scrape config
	p.waitGroup.Add(1)
	go func() {
		defer p.waitGroup.Done()

		p.API.LogInfo("Running scrape manager...")
		err2 := manager.Run(syncCh)
		if err2 != nil {
			p.API.LogError("scrape manager exited unexpectedly", "err", err2)
		}
	}()

	scpCfg := &config.Config{
		ScrapeConfigs: []*config.ScrapeConfig{
			{
				JobName:                    "prometheus",
				Scheme:                     "http",
				MetricsPath:                "metrics",
				ScrapeInterval:             model.Duration(time.Duration(*p.configuration.ScrapeIntervalSeconds) * time.Second),
				ScrapeTimeout:              model.Duration(time.Duration(*p.configuration.ScrapeTimeoutSeconds) * time.Second),
				BodySizeLimit:              units.Base2Bytes(*p.configuration.BodySizeLimitBytes),
				HonorLabels:                *p.configuration.HonorTimestamps,
				SampleLimit:                uint(*p.configuration.SampleLimit),
				NativeHistogramBucketLimit: uint(*p.configuration.BucketLimit),
			},
		},
	}
	manager.ApplyConfig(scpCfg)

	// In HA, we want to continuously check for changes to the cluster (e.g. nodes joining/leaving).
	// In not-HA, we still want to regenerate targets in case plugins
	// providing metrics (e.g. Calls) started after we did.
	p.waitGroup.Add(1)
	go func() {
		defer p.waitGroup.Done()

		// a minute should be the smallest amount of time to ping the table
		// as the default scrape interval is already a minute.
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()

		var db *sqlx.DB
		if p.isHA() {
			idb, err := p.client.Store.GetMasterDB()
			if err != nil {
				p.API.LogError("Could not initiate the database connection", "error", err.Error())
				return
			}
			db = sqlx.NewDb(idb, p.client.Store.DriverName())
			defer db.Close()
		}

		var currentList []*mmModel.ClusterDiscovery
		for {
			select {
			case <-ticker.C:
				if p.isHA() {
					list, err := pingClusterDiscoveryTable(db, *p.API.GetConfig().ClusterSettings.ClusterName)
					if err != nil {
						p.API.LogError("Could not ping the cluster discovery table", "error", err.Error())
						return
					}

					if !topologyChanged(currentList, list) {
						continue
					}
					currentList = list
				} else if p.coreNodes != nil {
					list, err := p.coreNodes()
					if err != nil {
						p.API.LogError("Could not list the Core nodes", "error", err.Error())
						continue
					}
					currentList = list
				}

				sync, err := p.generateTargetGroup(p.API.GetConfig(), currentList)
				if err != nil {
					p.API.LogError("Could not genarate target group for cluster", "error", err.Error())
					return
				}
				syncCh <- sync
			case <-p.closeChan:
				p.API.LogDebug("Cluster ping process stopped")
				return
			}
		}
	}()

	p.waitGroup.Add(1)
	go func() {
		defer p.waitGroup.Done()
		<-p.closeChan
		p.API.LogInfo("Stopping scrape manager...")
		manager.Stop()
	}()

	p.waitGroup.Add(1)
	go func() {
		defer p.waitGroup.Done()
		p.syncFileStore()
	}()

	return nil
}

func (p *Plugin) OnDeactivate() error {
	// the plugin mutex unlock panics if the lock was not acquired
	// so we need to check whether we actually acquired the lock
	if p.isHA() && p.singletonLockAcquired {
		defer p.client.Store.Close()
		defer p.singletonLock.Unlock()
	}

	p.tsdbLock.Lock()
	defer p.tsdbLock.Unlock()

	close(p.closeChan)
	p.waitGroup.Wait()

	p.API.LogInfo("Scrape manager stopped")

	if p.db != nil {
		return p.db.Close()
	}

	return nil
}

// ServeHTTP demonstrates a plugin that handles HTTP requests by greeting the world.
func (p *Plugin) ServeHTTP(_ *plugin.Context, w http.ResponseWriter, r *http.Request) {
	p.handler.ServeHTTP(w, r)
}
