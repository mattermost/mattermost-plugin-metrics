// Copyright (c) 2023-present Mattermost, Inc. All Rights Reserved.
// See LICENSE.txt for license information.

package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/oklog/ulid"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/tsdb"
	"github.com/stretchr/testify/require"

	"github.com/mattermost/mattermost/server/v8/platform/shared/filestore"
)

var remoteBlocksDir = filepath.Join(pluginDataDir, PluginName, tsdbDirName)

func writeFinishedBlock(t *testing.T, dir string) string {
	t.Helper()
	w, err := tsdb.NewBlockWriter(log.NewNopLogger(), dir, tsdb.DefaultBlockDuration)
	require.NoError(t, err)
	defer w.Close()

	app := w.Appender(context.Background())
	start := time.Now().Add(-10 * time.Minute)
	for i := range 5 {
		_, err = app.Append(0, labels.FromStrings("__name__", "up"), start.Add(time.Duration(i)*time.Minute).UnixMilli(), 1)
		require.NoError(t, err)
	}
	require.NoError(t, app.Commit())
	id, err := w.Flush(context.Background())
	require.NoError(t, err)
	return id.String()
}

func requireSameBlock(t *testing.T, want, got string) {
	t.Helper()
	require.NoError(t, filepath.WalkDir(want, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(want, path)
		if err != nil {
			return err
		}
		wantData, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		gotData, err := os.ReadFile(filepath.Join(got, rel))
		if err != nil {
			return err
		}
		require.Equal(t, wantData, gotData, rel)
		return nil
	}))
}

// hookedFileBackend calls onWrite before each write.
type hookedFileBackend struct {
	filestore.FileBackend
	onWrite func(path string)
}

func (b *hookedFileBackend) WriteFile(r io.Reader, path string) (int64, error) {
	b.onWrite(path)
	return b.FileBackend.WriteFile(r, path)
}

func TestPluginV2_ShutdownUploadsFinishedBlocks(t *testing.T) {
	for name, pod := range map[string]bool{"on the Core host": false, "in a pod": true} {
		t.Run(name, func(t *testing.T) {
			dataDir := t.TempDir()
			t.Setenv("MM_PLUGIN_LOCAL_FILESTORE_DIR", dataDir)
			dbPath := filepath.Join(t.TempDir(), tsdbDirName)
			if pod {
				t.Setenv("MM_PLUGIN_MODE", "mtls")
				t.Setenv("MM_CORE_GATEWAY_URL", "https://localhost:8443")
				dbPath = tsdbDirName
			}
			adapter, stop := runPluginV2(t, dbPath)
			dbDir := adapter.plugin.db.Dir()
			block := writeFinishedBlock(t, dbDir)
			uploaded := filepath.Join(dataDir, remoteBlocksDir, block)
			require.NoDirExists(t, uploaded)

			require.NoError(t, stop())
			requireSameBlock(t, filepath.Join(dbDir, block), uploaded)
		})
	}
}

func TestPluginV2_ShutdownStopsAtTheDeadline(t *testing.T) {
	dataDir := t.TempDir()
	t.Setenv("MM_PLUGIN_LOCAL_FILESTORE_DIR", dataDir)
	adapter := startPluginV2(t, filepath.Join(t.TempDir(), tsdbDirName))
	p := adapter.plugin
	block := writeFinishedBlock(t, p.db.Dir())
	uploaded := filepath.Join(dataDir, remoteBlocksDir, block)

	backend := p.fileBackend
	blocked := make(chan struct{})
	release := sync.OnceFunc(func() { close(blocked) })
	t.Cleanup(release)
	p.fileBackend = &hookedFileBackend{FileBackend: backend, onWrite: func(path string) {
		if filepath.Base(path) == "index" {
			<-blocked
		}
	}}

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	require.ErrorIs(t, adapter.OnShutdown(ctx), context.DeadlineExceeded)
	require.Less(t, time.Since(start), 2*time.Second)

	release()
	p.syncLock.Lock()
	p.fileBackend = backend
	p.syncLock.Unlock()
	require.DirExists(t, uploaded)
	require.NoFileExists(t, filepath.Join(uploaded, metaFileName), "a block that was cut off must not look complete")

	require.NoError(t, adapter.OnShutdown(context.Background()))
	requireSameBlock(t, filepath.Join(p.db.Dir(), block), uploaded)
}

func TestCleanupRemovesOldPartialBlocks(t *testing.T) {
	dataDir := t.TempDir()
	t.Setenv("MM_PLUGIN_LOCAL_FILESTORE_DIR", dataDir)
	p := startPluginV2(t, filepath.Join(t.TempDir(), tsdbDirName)).plugin

	partial := func(created time.Time) string {
		dir := filepath.Join(dataDir, remoteBlocksDir, ulid.MustNew(ulid.Timestamp(created), nil).String())
		require.NoError(t, os.MkdirAll(dir, 0o700))
		return dir
	}
	oldBlock, newBlock := partial(time.Now().AddDate(0, 0, -20)), partial(time.Now())

	require.NoError(t, p.cleanupRemote(remoteBlocksDir, 15))
	require.NoDirExists(t, oldBlock)
	require.DirExists(t, newBlock, "another replica may still be uploading it")
}

func TestReplicasUploadToOneFileStore(t *testing.T) {
	dataDir := t.TempDir()
	bundleDir, err := filepath.Abs("..")
	require.NoError(t, err)
	t.Setenv("MM_PLUGIN_LOCAL_FILESTORE_DIR", dataDir)
	t.Setenv("MM_PLUGIN_BUNDLE_DIR", bundleDir)
	t.Chdir(t.TempDir())

	var replicas []*pluginV2Adapter
	var blocks []string
	for range 2 {
		adapter := startPluginV2(t, filepath.Join(t.TempDir(), tsdbDirName))
		replicas = append(replicas, adapter)
		blocks = append(blocks, writeFinishedBlock(t, adapter.plugin.db.Dir()))
	}

	var wg sync.WaitGroup
	errs := make([]error, len(replicas))
	for i, adapter := range replicas {
		wg.Go(func() { errs[i] = adapter.OnShutdown(context.Background()) })
	}
	wg.Wait()

	for i, adapter := range replicas {
		require.NoError(t, errs[i])
		requireSameBlock(t, filepath.Join(adapter.plugin.db.Dir(), blocks[i]), filepath.Join(dataDir, remoteBlocksDir, blocks[i]))
	}

	dump, err := replicas[0].plugin.createDump(context.Background(), "dump-1", time.Now().Add(-time.Hour), time.Now(), remoteBlocksDir)
	require.NoError(t, err)
	require.FileExists(t, filepath.Join(dataDir, dump.Path))

	_, err = tsdb.Open(replicas[0].plugin.db.Dir(), nil, nil, tsdb.DefaultOptions(), nil)
	require.ErrorContains(t, err, "lock DB directory", "replicas must not share one database directory")
}
