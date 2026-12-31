package dbcore

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// settingsBlock is a read of the held connection that sets the database's directories
// to list, as an engine's server block does.
type settingsBlock struct {
	*fakeBlock

	directories *VolumeDirectories
	list        []VolumeDirectory
}

func (b *settingsBlock) Read(ctx context.Context, c Cycle[*fakeQuerier, fakeFacts], body io.Writer) (SampleHeader, error) {
	b.directories.Set(b.list)

	return b.fakeBlock.Read(ctx, c, body)
}

var testDirectories = []VolumeDirectory{
	{Name: "data_directory", Path: "/var/lib/db/main"},
	{Name: "wal", Path: "/var/lib/db/main/wal"},
}

// samplerWithHostVolumes returns a sampler of the target, same-host, server and
// host_volumes blocks; the server block names list, and each volume is measured by
// usage.
func samplerWithHostVolumes(tm *testMonitor, sameHost *testSameHostBlock, list []VolumeDirectory,
	usage func(string) (VolumeUsage, error),
) *Sampler[*fakeQuerier, fakeFacts] {
	sampler, _ := samplerNamingDirectories(tm, sameHost, list, usage)

	return sampler
}

// samplerNamingDirectories is samplerWithHostVolumes, also returning the server block.
func samplerNamingDirectories(tm *testMonitor, sameHost *testSameHostBlock, list []VolumeDirectory,
	usage func(string) (VolumeUsage, error),
) (*Sampler[*fakeQuerier, fakeFacts], *settingsBlock) {
	directories := &VolumeDirectories{}
	server := &settingsBlock{fakeBlock: readBlock("server"), directories: directories, list: list}

	sampler := samplerWithSameHostBlock(tm, sameHost)
	sampler.Blocks = append(sampler.Blocks, server, &HostVolumesBlock[*fakeQuerier, fakeFacts]{
		SameHost:    sameHost.SameHostBlock,
		Directories: directories,
		Usage:       usage,
	})

	return sampler, server
}

func usageOf(volumes map[string]VolumeUsage, errs map[string]error) func(string) (VolumeUsage, error) {
	return func(path string) (VolumeUsage, error) {
		if err, ok := errs[path]; ok {
			return VolumeUsage{}, err
		}

		return volumes[path], nil
	}
}

// hostVolumesBlockOf returns the host_volumes block's sample line and body from a
// sample file; empty where it has none.
func hostVolumesBlockOf(file string) string {
	_, block, found := strings.Cut(file, " source=host_volumes ")
	if !found {
		return ""
	}

	block, _, _ = strings.Cut(block, "\n# ")

	return "source=host_volumes " + block + "\n"
}

func TestHostVolumesBlockMeasuresEachDirectoryOnTheDatabasesHost(t *testing.T) {
	sameHost := newTestSameHostBlock(checked(OnDBHostYes, "backend_pid", "", ""))
	usage := usageOf(map[string]VolumeUsage{
		"/var/lib/db/main":     {Total: 1000, Available: 400},
		"/var/lib/db/main/wal": {Total: 500, Available: 500},
	}, nil)

	result, file := sample(t, samplerWithHostVolumes(newTestMonitor(), sameHost, testDirectories, usage), cycleStart(1), 0)

	assert.Equal(t, lines(
		"source=host_volumes start_ts= end_ts= duration_ms= status=OK rows=2 truncated=false scope=cluster ts=2026-10-27T09:01:00.000Z",
		"directory,path,used_bytes,total_bytes,error",
		"data_directory,/var/lib/db/main,600,1000,",
		"wal,/var/lib/db/main/wal,0,500,",
	), hostVolumesBlockOf(file))
	assert.Equal(t, StatusComplete, result.Status, "the block is no read of the database")
}

func TestHostVolumesBlockKeepsTheRowOfADirectoryItCannotMeasure(t *testing.T) {
	sameHost := newTestSameHostBlock(checked(OnDBHostYes, "backend_pid", "", ""))
	directories := []VolumeDirectory{
		{Name: "data_directory", Path: "/data"},
		{Name: "wal", Path: "/data/pg_wal"},
		{Name: "binary_log", Path: "/gone"},
		{Name: "archive", Path: "/stale"},
	}
	usage := usageOf(map[string]VolumeUsage{"/data": {Total: 100, Available: 25}}, map[string]error{
		"/data/pg_wal": &fs.PathError{Op: "statfs", Path: "/data/pg_wal", Err: syscall.EACCES},
		"/gone":        &fs.PathError{Op: "statfs", Path: "/gone", Err: syscall.ENOENT},
		"/stale":       errors.New("stale file handle"),
	})

	_, file := sample(t, samplerWithHostVolumes(newTestMonitor(), sameHost, directories, usage), cycleStart(1), 0)

	assert.Contains(t, hostVolumesBlockOf(file), lines(
		"directory,path,used_bytes,total_bytes,error",
		"data_directory,/data,75,100,",
		"wal,/data/pg_wal,,,permission_denied",
		"binary_log,/gone,,,not_found",
		"archive,/stale,,,other",
	))
}

func TestHostVolumesBlockCountsNoMoreThanTheVolumeAsAvailable(t *testing.T) {
	sameHost := newTestSameHostBlock(checked(OnDBHostYes, "backend_pid", "", ""))
	usage := usageOf(map[string]VolumeUsage{"/var/lib/db/main": {Total: 100, Available: 120}}, nil)

	_, file := sample(t, samplerWithHostVolumes(newTestMonitor(), sameHost, testDirectories[:1], usage), cycleStart(1), 0)

	assert.Contains(t, hostVolumesBlockOf(file), "\ndata_directory,/var/lib/db/main,0,100,\n")
}

func TestHostVolumesBlockIsLeftOutOffTheDatabasesHost(t *testing.T) {
	for _, answer := range []SameHostCheck{
		checked(OnDBHostNo, "", "", "pid_absent"),
		checked(OnDBHostUnknown, "", "", "container"),
	} {
		sameHost := newTestSameHostBlock(answer)
		measured := false
		usage := func(string) (VolumeUsage, error) {
			measured = true

			return VolumeUsage{}, nil
		}

		_, file := sample(t, samplerWithHostVolumes(newTestMonitor(), sameHost, testDirectories, usage), cycleStart(1), 0)

		assert.Empty(t, hostVolumesBlockOf(file), "the volumes of another machine are not sent: %s", answer.Answer.OnDBHost)
		assert.False(t, measured)
	}
}

func TestHostVolumesBlockWithNoDirectoriesNamedSaysThereWasNoConnection(t *testing.T) {
	sameHost := newTestSameHostBlock()
	sameHost.DeclaredOnDBHost = true

	_, file := sample(t, samplerWithHostVolumes(newTestMonitor(errors.New("refused")), sameHost, testDirectories,
		usageOf(nil, nil)), cycleStart(1), 0)

	assert.Equal(t, lines(
		"source=host_volumes start_ts= end_ts= duration_ms= status=OK rows=0 truncated=false scope=cluster reason=no_connection ts=2026-10-27T09:01:00.000Z",
		"directory,path,used_bytes,total_bytes,error",
	), hostVolumesBlockOf(file))
}

func TestHostVolumesBlockAfterAConnectionWhereNoReadNamedTheDirectoriesSaysTheSettingsWereNotRead(t *testing.T) {
	tm := newTestMonitor(nil, errors.New("refused"))
	sameHost := newTestSameHostBlock(checked(OnDBHostYes, "backend_pid", "", ""))

	// No server block, as where the server's settings read fails in every cycle.
	sampler := samplerWithSameHostBlock(tm, sameHost)
	sampler.Blocks = append(sampler.Blocks, &HostVolumesBlock[*fakeQuerier, fakeFacts]{
		SameHost: sameHost.SameHostBlock, Directories: &VolumeDirectories{}, Usage: usageOf(nil, nil),
	})

	_, connected := sample(t, sampler, cycleStart(1), 0)

	tm.conns[0].lost = true

	result, refused := sample(t, sampler, cycleStart(2), 0)
	require.Equal(t, StatusConnectFailed, result.Status)

	for i, file := range []string{connected, refused} {
		assert.Contains(t, hostVolumesBlockOf(file), " status=OK rows=0 truncated=false scope=cluster reason=settings_unread ",
			"sample %d's host_volumes", i+1)
	}
}

func TestHostVolumesBlockOfARoleThatMayNotReadTheDirectoriesSaysPermissionDenied(t *testing.T) {
	sameHost := newTestSameHostBlock(checked(OnDBHostYes, "backend_pid", "", ""))

	_, file := sample(t, samplerWithHostVolumes(newTestMonitor(), sameHost, nil, usageOf(nil, nil)), cycleStart(1), 0)

	assert.Equal(t, lines(
		"source=host_volumes start_ts= end_ts= duration_ms= status=OK rows=0 truncated=false scope=cluster reason=permission_denied ts=2026-10-27T09:01:00.000Z",
		"directory,path,used_bytes,total_bytes,error",
	), hostVolumesBlockOf(file))
}

func TestHostVolumesBlockMeasuresTheDirectoriesLastNamedThroughAnOutage(t *testing.T) {
	tm := newTestMonitor(nil, errors.New("refused"))
	sameHost := newTestSameHostBlock(checked(OnDBHostYes, "backend_pid", "", ""))
	usage := usageOf(map[string]VolumeUsage{
		"/var/lib/db/main":     {Total: 1000, Available: 10},
		"/var/lib/db/main/wal": {Total: 1000, Available: 10},
	}, nil)
	sampler := samplerWithHostVolumes(tm, sameHost, testDirectories, usage)

	sample(t, sampler, cycleStart(1), 0)

	tm.conns[0].lost = true

	result, file := sample(t, sampler, cycleStart(2), 0)

	require.Equal(t, StatusConnectFailed, result.Status)
	assert.Equal(t, OnDBHostByCarried, result.SameHost.By)
	assert.Contains(t, hostVolumesBlockOf(file), lines(
		"directory,path,used_bytes,total_bytes,error",
		"data_directory,/var/lib/db/main,990,1000,",
		"wal,/var/lib/db/main/wal,990,1000,",
	), "a full disk is still reported while the database is down")
}

func TestHostVolumesBlockTakesTheDirectoriesTheDatabaseNamesNext(t *testing.T) {
	sameHost := newTestSameHostBlock(checked(OnDBHostYes, "backend_pid", "", ""), checked(OnDBHostYes, "backend_pid", "", ""))
	sampler, server := samplerNamingDirectories(newTestMonitor(), sameHost, testDirectories, usageOf(nil, nil))

	sample(t, sampler, cycleStart(1), 0)

	server.list = nil

	_, file := sample(t, sampler, cycleStart(2), 0)

	assert.Contains(t, hostVolumesBlockOf(file), " reason=permission_denied ",
		"a role that may no longer read the directories does not measure the ones named before")
}

func TestVolumeErrorClassifiesByTheErrorItself(t *testing.T) {
	assert.Equal(t, "permission_denied", volumeError(&fs.PathError{Err: syscall.EACCES}))
	assert.Equal(t, "permission_denied", volumeError(fs.ErrPermission))
	assert.Equal(t, "not_found", volumeError(&fs.PathError{Err: syscall.ENOENT}))
	assert.Equal(t, "other", volumeError(errors.New("input/output error")))
}

func TestVolumeUsageMeasuresThisMachine(t *testing.T) {
	usage, err := volumeUsage(t.TempDir())
	require.NoError(t, err)

	assert.Positive(t, usage.Total)
	assert.LessOrEqual(t, usage.Available, usage.Total)

	_, err = volumeUsage(filepath.Join(t.TempDir(), "absent"))
	require.Error(t, err)
	assert.Equal(t, "not_found", volumeError(err))
}
