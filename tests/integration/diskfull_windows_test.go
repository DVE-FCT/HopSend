//go:build windows

package integration

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unsafe"

	cv1 "github.com/DVE-FCT/HopSend/contracts/control/v1"
	mv1 "github.com/DVE-FCT/HopSend/contracts/manifest/v1"
	"github.com/DVE-FCT/HopSend/internal/agent/httpapi"
	"github.com/DVE-FCT/HopSend/internal/app"
	"github.com/DVE-FCT/HopSend/internal/engine"
	"github.com/DVE-FCT/HopSend/internal/filesystem"
	"github.com/DVE-FCT/HopSend/internal/folder"
	"github.com/DVE-FCT/HopSend/internal/manifest"
	"github.com/DVE-FCT/HopSend/internal/nodeclient"
	"github.com/DVE-FCT/HopSend/internal/storage/sqlite"
	"golang.org/x/sys/windows"
)

type smallVolumeMarker struct {
	GUID string `json:"volume_guid"`
	Run  string `json:"run_id"`
}

type smallVolumeOutcome struct {
	Scenario               string `json:"scenario"`
	FillErrorCode          uint32 `json:"fill_windows_error"`
	FailureObserved        bool   `json:"transfer_failure_observed"`
	DiskFullError          bool   `json:"transfer_disk_full_classified"`
	ConfirmedBefore        int    `json:"confirmed_before_recovery"`
	Reused                 int    `json:"reused_chunks_after_recovery"`
	PublishedBefore        bool   `json:"published_before_recovery"`
	SHA256                 string `json:"final_sha256"`
	Recovered              bool   `json:"recovered"`
	ReceiverErrorCode      string `json:"receiver_error_code,omitempty"`
	ReceiverState          string `json:"receiver_state_before_recovery,omitempty"`
	ReceiverRetainedChunks int    `json:"receiver_confirmed_after_restart,omitempty"`
	FreeBefore             uint64 `json:"volume_free_before_bytes"`
	FreeAfter              uint64 `json:"volume_free_after_bytes"`
}

// This opt-in test refuses ordinary/system volumes. The matching PowerShell
// harness creates a fresh bounded VHD and verifies its backing image before
// setting these variables. No disk-full injection runs during normal CI.
func TestDedicatedSmallVolumeDiskFullRecovery(t *testing.T) {
	root, reportPath := os.Getenv("HOPSEND_P41_VOLUME"), os.Getenv("HOPSEND_P41_DISK_REPORT")
	if root == "" || reportPath == "" {
		t.Skip("requires scripts/perf/test-small-volume.ps1 and its new dedicated VHD")
	}
	root, err := filepath.Abs(root)
	if err != nil || len(filepath.VolumeName(root)) != 2 || filepath.Base(root) != "HopSend-validation" || filepath.Dir(root) != filepath.VolumeName(root)+`\` {
		t.Fatal("test root must be a dedicated drive's HopSend-validation directory")
	}
	volume := filepath.VolumeName(root) + `\`
	volumeGUID := func(path string) string {
		p, e := windows.UTF16PtrFromString(path)
		if e != nil {
			t.Fatal(e)
		}
		b := make([]uint16, 260)
		if e = windows.GetVolumeNameForVolumeMountPoint(p, &b[0], uint32(len(b))); e != nil {
			t.Fatal(e)
		}
		return windows.UTF16ToString(b)
	}
	guid := volumeGUID(volume)
	systemVolume := filepath.VolumeName(os.Getenv("SystemRoot")) + `\`
	if systemVolume == `\` || strings.EqualFold(guid, volumeGUID(systemVolume)) {
		t.Fatal("refusing the Windows system volume")
	}
	var marker smallVolumeMarker
	b, err := os.ReadFile(filepath.Join(root, "volume-sentinel.json"))
	if err != nil || json.Unmarshal(b, &marker) != nil || marker.Run == "" || !strings.EqualFold(marker.GUID, guid) {
		t.Fatal("dedicated VHD sentinel does not match the actual mounted volume", err)
	}
	p, _ := windows.UTF16PtrFromString(volume)
	label, fs := make([]uint16, 260), make([]uint16, 260)
	if err := windows.GetVolumeInformation(p, &label[0], 260, nil, nil, nil, &fs[0], 260); err != nil || windows.UTF16ToString(label) != "HOPSEND-P41" || windows.UTF16ToString(fs) != "NTFS" {
		t.Fatal("expected freshly created HOPSEND-P41 NTFS volume", err)
	}
	var available, total, free uint64
	if err := windows.GetDiskFreeSpaceEx(p, &available, &total, &free); err != nil || total < 32<<20 || total > 256<<20 {
		t.Fatal("volume must be between 32 and 256 MiB", total, err)
	}
	if strings.EqualFold(filepath.VolumeName(reportPath), filepath.VolumeName(root)) {
		t.Fatal("evidence must be outside the injected volume")
	}
	run := filepath.Join(root, "test-"+marker.Run)
	if filepath.Base(run) != "test-"+marker.Run || strings.ContainsAny(marker.Run, `/\:`) {
		t.Fatal("invalid run identifier")
	}
	if err := os.Mkdir(run, 0700); err != nil {
		t.Fatal("refusing reused test directory", err)
	}
	results := []smallVolumeOutcome{}
	defer func() {
		data, err := json.MarshalIndent(struct {
			Schema   int                  `json:"schema_version"`
			At       string               `json:"observed_at"`
			Bytes    uint64               `json:"volume_bytes"`
			Complete bool                 `json:"complete"`
			Results  []smallVolumeOutcome `json:"results"`
		}{1, time.Now().UTC().Format(time.RFC3339Nano), total, !t.Failed() && len(results) == 7, results}, "", "  ")
		if err == nil {
			var f *os.File
			f, err = os.OpenFile(reportPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
			if err == nil {
				_, err = f.Write(append(data, '\n'))
				err = errors.Join(err, f.Close())
			}
		}
		if err != nil {
			t.Error("cannot save disk evidence", err)
		}
	}()
	// The source and content store stay off the injected volume.
	sourceDir := t.TempDir()
	data := bytes.Repeat([]byte("HopSend-real-ENOSPC-"), 220000)
	source := filepath.Join(sourceDir, "synthetic.bin")
	if err := os.WriteFile(source, data, 0600); err != nil {
		t.Fatal(err)
	}
	m, err := manifest.Publish(t.Context(), source, filepath.Join(sourceDir, "content"), "files", manifest.MinChunkSize)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(filepath.Join(sourceDir, "content", "objects", m.ContentID), 0600) })
	for _, scenario := range []string{"write", "sqlite", "publishing", "renamed"} {
		t.Run(scenario, func(t *testing.T) {
			result := smallVolumeOutcome{Scenario: scenario}
			defer func() { results = append(results, result) }()
			result.FreeBefore = waitSmallVolumeFree(t, run, 16<<20)
			dir := filepath.Join(run, scenario)
			if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
			// SQLite scenario isolates a full journal volume from the data volume.
			destination := filepath.Join(dir, "result.bin")
			database := filepath.Join(t.TempDir(), "state.db")
			if scenario == "sqlite" {
				database = filepath.Join(dir, "state.db")
				destination = filepath.Join(t.TempDir(), "result.bin")
			}
			store, err := sqlite.Open(database)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = store.Close() }()
			injected := false
			filler := filepath.Join(dir, "owned-filler.bin")
			t.Cleanup(func() { _ = os.Remove(filler) })
			synced, committed := map[int]bool{}, map[int]bool{}
			opts := engine.DownloadOptions{Manifest: m, RemotePath: "synthetic", Destination: destination, Workers: 1, Journal: store, OpenSource: func(context.Context) (engine.RangeSource, error) { return &memoryVolumeSource{data}, nil }}
			opts.Boundary = func(point string, chunk int) error {
				if point == "synced" {
					synced[chunk] = true
				} else if point == "confirmed" {
					committed[chunk] = true
				}
				want := scenario
				if scenario == "write" {
					want = "confirmed"
				} else if scenario == "sqlite" {
					want = "synced"
				}
				if !injected && point == want && (chunk == 0 || chunk == -1) {
					injected = true
					if scenario == "write" {
						// Truncate can retain NTFS allocation while the engine owns
						// another handle. Deallocate only unconfirmed extents with
						// the native sparse-range API so WriteAt must allocate again.
						task, e := store.Get(t.Context(), engine.TaskID(m.ManifestID, destination))
						if e != nil {
							return e
						}
						if e = deallocateUnconfirmedSuffix(task.Staging, m.ChunkSizeBytes, m.SizeBytes); e != nil {
							return e
						}
					}
					code, e := fillDedicatedVolume(t.Context(), filler, total)
					result.FillErrorCode = code
					return e
				}
				return nil
			}
			_, transferErr := engine.Download(t.Context(), opts)
			result.FailureObserved = transferErr != nil
			result.DiskFullError = isActualDiskFull(transferErr)
			if !injected || result.FillErrorCode == 0 {
				t.Fatal("did not obtain real Windows disk-full error", transferErr, result.FreeBefore)
			}
			_, statErr := os.Stat(destination)
			result.PublishedBefore = statErr == nil
			if result.PublishedBefore {
				actual, err := os.ReadFile(destination)
				if err != nil || !bytes.Equal(actual, data) {
					t.Fatal("partial data published", err)
				}
			}
			// Release only our own filler; retain VHD and task evidence for review.
			if err := os.Remove(filler); err != nil {
				t.Fatal(err)
			}
			result.FreeAfter = waitSmallVolumeFree(t, run, 16<<20)
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			store, err = sqlite.Open(database)
			if err != nil {
				t.Fatal("journal did not reopen after ENOSPC", err)
			}
			task, err := store.Get(t.Context(), engine.TaskID(m.ManifestID, destination))
			if err != nil {
				t.Fatal(err)
			}
			result.ConfirmedBefore = len(task.Confirmed)
			if scenario == "write" {
				if !result.DiskFullError || result.PublishedBefore || len(task.Confirmed) < 1 || len(task.Confirmed) >= len(m.Chunks) || len(committed) != len(task.Confirmed) {
					t.Fatal("write or Sync full falsely confirmed or published", result, transferErr)
				}
				for _, chunk := range task.Confirmed {
					if !synced[chunk] || !committed[chunk] {
						t.Fatal("write/Sync failure falsely confirmed a block", chunk)
					}
				}
			}
			if scenario == "sqlite" {
				// WAL may have already allocated pages: those successful commits
				// are valid. The actual failed confirmation must stay absent.
				if !result.DiskFullError || result.PublishedBefore || len(task.Confirmed) >= len(m.Chunks) || len(committed) != len(task.Confirmed) || len(synced) <= len(committed) {
					t.Fatal("SQLite full falsely confirmed or published", result, transferErr)
				}
				for _, chunk := range task.Confirmed {
					if !synced[chunk] || !committed[chunk] {
						t.Fatal("journal contains an unsynced or failed confirmation", chunk)
					}
				}
			}
			opts.Journal, opts.Boundary = store, nil
			recovered, err := engine.Download(t.Context(), opts)
			if err != nil || recovered.SHA256 != m.ContentID || recovered.ReusedChunks != len(task.Confirmed) {
				t.Fatal("recovery failed or trusted unconfirmed chunks", recovered, result, err)
			}
			actual, err := os.ReadFile(destination)
			if err != nil || !bytes.Equal(actual, data) {
				t.Fatal("final independent verification failed", err)
			}
			result.Reused, result.SHA256, result.Recovered = recovered.ReusedChunks, recovered.SHA256, true
			t.Logf("actual dedicated NTFS volume: %+v", result)
		})
	}
	t.Run("download-folder", func(t *testing.T) {
		smallVolumeFolderDownload(t, filepath.Join(run, "download-folder"), total, func(value smallVolumeOutcome) { results = append(results, value) })
	})
	for _, scenario := range []string{"upload-finalize-journal", "upload-folder"} {
		t.Run(scenario, func(t *testing.T) {
			smallVolumeUpload(t, scenario, filepath.Join(run, scenario), total, func(value smallVolumeOutcome) { results = append(results, value) })
		})
	}
}

func waitSmallVolumeFree(t *testing.T, path string, minimum uint64) uint64 {
	t.Helper()
	deadline := time.NewTimer(8 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		available, err := filesystem.AvailableBytes(path)
		if err != nil {
			t.Fatal(err)
		}
		if available >= minimum {
			return available
		}
		select {
		case <-deadline.C:
			t.Fatal("owned filler was removed but dedicated free space has not returned", available, minimum)
		case <-t.Context().Done():
			t.Fatal(t.Context().Err())
		case <-tick.C:
		}
	}
}

func TestSmallVolumeGuardRejectsSystemDrive(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.VolumeName(os.Getenv("SystemRoot")) + `\HopSend-validation`
	if !filepath.IsAbs(root) {
		t.Fatal("system root not available")
	}
	report := filepath.Join(t.TempDir(), "must-not-write.json")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, exe, "-test.run=^TestDedicatedSmallVolumeDiskFullRecovery$", "-test.v")
	for _, value := range os.Environ() {
		if !strings.HasPrefix(strings.ToUpper(value), "HOPSEND_P41_VOLUME=") && !strings.HasPrefix(strings.ToUpper(value), "HOPSEND_P41_DISK_REPORT=") {
			command.Env = append(command.Env, value)
		}
	}
	command.Env = append(command.Env, "HOPSEND_P41_VOLUME="+root, "HOPSEND_P41_DISK_REPORT="+report)
	output, err := command.CombinedOutput()
	if err == nil || !bytes.Contains(output, []byte("refusing the Windows system volume")) || ctx.Err() != nil {
		t.Fatal("system disk guard did not reject before injection", err, string(output))
	}
	if _, err := os.Stat(report); !os.IsNotExist(err) {
		t.Fatal("guard wrote a success report", err)
	}
}

func TestSparseFaultFixtureReleasesOnlyUnconfirmedExtents(t *testing.T) {
	path := filepath.Join(t.TempDir(), "owned-staging.bin")
	data := bytes.Repeat([]byte{0x69}, 4<<20)
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close() // Same live handle as the engine keeps during injection.
	allocation := func() int64 {
		var info struct {
			Allocated, EndOfFile int64
			Links                uint32
			DeletePending, Dir   byte
		}
		if err := windows.GetFileInformationByHandleEx(windows.Handle(f.Fd()), windows.FileStandardInfo, (*byte)(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
			t.Fatal(err)
		}
		return info.Allocated
	}
	before := allocation()
	if err := deallocateUnconfirmedSuffix(path, 64<<10, int64(len(data))); err != nil {
		t.Fatal(err)
	}
	if n, err := f.ReadAt(data, 0); err != nil || n != len(data) {
		t.Fatal("injection changed logical length", n, err)
	}
	if !bytes.Equal(data[:64<<10], bytes.Repeat([]byte{0x69}, 64<<10)) || !bytes.Equal(data[64<<10:], make([]byte, len(data)-(64<<10))) {
		t.Fatal("sparse injection changed confirmed prefix or retained unconfirmed bytes")
	}
	after := allocation()
	if before-after < 3<<20 {
		t.Fatal("native sparse fixture did not release physical allocation", before, after)
	}
}

func smallVolumeFolder(t *testing.T) (mv1.Manifest, string, []byte) {
	t.Helper()
	dir := t.TempDir()
	source := filepath.Join(dir, "中文目录")
	if err := os.MkdirAll(filepath.Join(source, "空目录"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"第一部分.bin", "第二部分.bin"} {
		if err := os.WriteFile(filepath.Join(source, name), bytes.Repeat([]byte{0x37, 0x8a, 0xd9, 0x12}, 512<<10), 0600); err != nil {
			t.Fatal(err)
		}
	}
	content := filepath.Join(dir, "content")
	m, err := app.Publish(t.Context(), source, content, "inbox", manifest.MinChunkSize)
	if err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(content, "objects", m.ContentID)
	t.Cleanup(func() { _ = os.Chmod(archive, 0600) })
	data, err := os.ReadFile(archive)
	if err != nil {
		t.Fatal(err)
	}
	return m, archive, data
}

func reserveSmallVolumeHeadroom(t *testing.T, filler string) string {
	t.Helper()
	path := filler + ".headroom"
	t.Cleanup(func() { _ = os.Remove(path) })
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.Write(bytes.Repeat([]byte{0xa3}, 1<<20))
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		t.Fatal(err)
	}
	return path
}

func releaseSmallVolumeHeadroom(t *testing.T, path string) {
	t.Helper()
	// A separate, closed file can be deleted even when no free metadata blocks
	// remain. Converting a full filler into a sparse file itself needs space.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	available, err := filesystem.AvailableBytes(filepath.Dir(path))
	if err != nil || available < 1<<20 || available >= 2<<20 {
		t.Fatal("unexpected headroom; cannot claim extraction disk-full", available, err)
	}
}

func smallVolumeFolderDownload(t *testing.T, dir string, total uint64, record func(smallVolumeOutcome)) (result smallVolumeOutcome) {
	t.Helper()
	result.Scenario = "download-folder"
	defer func() { record(result) }()
	result.FreeBefore = waitSmallVolumeFree(t, filepath.Dir(dir), 16<<20)
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	m, archive, data := smallVolumeFolder(t)
	destination := filepath.Join(dir, "接收目录")
	database := filepath.Join(t.TempDir(), "state.db")
	store, err := sqlite.Open(database)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	filler := filepath.Join(dir, "owned-filler.bin")
	t.Cleanup(func() { _ = os.Remove(filler) })
	opts := engine.DownloadOptions{Manifest: m, RemotePath: "synthetic-folder", Destination: destination, Workers: 1, Journal: store, OpenSource: func(context.Context) (engine.RangeSource, error) { return &memoryVolumeSource{data}, nil }}
	opts.Boundary = func(point string, _ int) error {
		if point == "publishing" {
			spare := reserveSmallVolumeHeadroom(t, filler)
			code, err := fillDedicatedVolume(t.Context(), filler, total)
			result.FillErrorCode = code
			if err == nil {
				// Allow staging metadata/partial data, but not the full expansion.
				releaseSmallVolumeHeadroom(t, spare)
			}
			return err
		}
		return nil
	}
	_, transferErr := engine.Download(t.Context(), opts)
	result.FailureObserved, result.DiskFullError = transferErr != nil, isActualDiskFull(transferErr)
	if transferErr == nil || result.FillErrorCode == 0 {
		t.Fatal("full-volume folder expansion was not rejected", transferErr)
	}
	if _, err := os.Stat(destination); !os.IsNotExist(err) {
		t.Fatal("incomplete folder became visible", err)
	}
	if err := os.Remove(filler); err != nil {
		t.Fatal(err)
	}
	result.FreeAfter = waitSmallVolumeFree(t, filepath.Dir(dir), 16<<20)
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = sqlite.Open(database)
	if err != nil {
		t.Fatal(err)
	}
	task, err := store.Get(t.Context(), engine.TaskID(m.ManifestID, destination))
	if err != nil || len(task.Confirmed) != len(m.Chunks) || task.State != "publishing" {
		t.Fatal("folder failure lost confirmed archive or publication state", task, err)
	}
	if info, err := os.Stat(task.Staging + ".folder"); err != nil || !info.IsDir() || folder.Verify(t.Context(), archive, task.Staging+".folder") == nil {
		t.Fatal("expected an incomplete expansion to be reconciled", err)
	}
	result.ConfirmedBefore = len(task.Confirmed)
	opts.Journal, opts.Boundary = store, nil
	recovered, err := engine.Download(t.Context(), opts)
	if err != nil || recovered.ReusedChunks != len(m.Chunks) || recovered.SHA256 != m.ContentID {
		t.Fatal("folder archive not reused safely", recovered, err)
	}
	if err := folder.VerifyContent(t.Context(), archive, destination, m.ContentID); err != nil {
		t.Fatal("independent folder verification failed", err)
	}
	result.Reused, result.SHA256, result.Recovered = recovered.ReusedChunks, recovered.SHA256, true
	return result
}

func smallVolumeUpload(t *testing.T, scenario, dir string, total uint64, recordOutcome func(smallVolumeOutcome)) (result smallVolumeOutcome) {
	t.Helper()
	result.Scenario = scenario
	defer func() { recordOutcome(result) }()
	result.FreeBefore = waitSmallVolumeFree(t, filepath.Dir(dir), 16<<20)
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	m, archive, data := smallVolumeFolder(t)
	if scenario == "upload-finalize-journal" {
		sourceDir := t.TempDir()
		source := filepath.Join(sourceDir, "source.bin")
		data = bytes.Repeat([]byte{0xc1, 0x3e, 0x59}, 1<<20)
		if err := os.WriteFile(source, data, 0600); err != nil {
			t.Fatal(err)
		}
		var err error
		m, err = manifest.Publish(t.Context(), source, filepath.Join(sourceDir, "content"), "inbox", manifest.MinChunkSize)
		if err != nil {
			t.Fatal(err)
		}
		archive = filepath.Join(sourceDir, "content", "objects", m.ContentID)
		t.Cleanup(func() { _ = os.Chmod(archive, 0600) })
	}
	inbox := filepath.Join(dir, "inbox")
	state := filepath.Join(t.TempDir(), "state")
	if scenario == "upload-finalize-journal" {
		inbox, state = filepath.Join(t.TempDir(), "inbox"), filepath.Join(dir, "state")
	}
	if err := os.Mkdir(inbox, 0700); err != nil {
		t.Fatal(err)
	}
	agent := startAgentConfigured(t, func(cfg *httpapi.Config) {
		cfg.Shares = append(cfg.Shares, httpapi.Share{ID: "inbox", Path: inbox, Writable: true})
		cfg.Credentials[0].UploadShareIDs = []string{"inbox"}
		cfg.StateDirectory = state
	})
	client := agent.client(t)
	session, err := client.CreateUpload(t.Context(), cv1.CreateUpload{RequestID: strings.Repeat("e", 64), ShareID: "inbox", Target: "收到的内容", Manifest: m})
	if err != nil {
		t.Fatal(err)
	}
	store, err := sqlite.Open(filepath.Join(state, "agent.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	record, err := store.Upload(t.Context(), session.ID)
	if err != nil {
		t.Fatal(err)
	}
	// Only fixture byte delivery bypasses SFTP. All receiver ownership, hashes,
	// Sync, confirmation, finalization and restart reconciliation are production.
	if err := os.WriteFile(filepath.Join(inbox, record.Staging), data, 0600); err != nil {
		t.Fatal(err)
	}
	for _, chunk := range m.Chunks {
		if _, err := client.ConfirmUpload(t.Context(), session.ID, chunk.Index); err != nil {
			t.Fatal(err)
		}
	}
	filler := filepath.Join(dir, "owned-filler.bin")
	t.Cleanup(func() { _ = os.Remove(filler) })
	spare := ""
	if scenario == "upload-folder" {
		spare = reserveSmallVolumeHeadroom(t, filler)
	} else {
		// Existing WAL capacity can legitimately allow finalization on a full
		// filesystem. Checkpoint/truncate before injection forces its next real
		// transaction to allocate new pages; no database error is mocked.
		connection, err := sql.Open("sqlite", filepath.Join(state, "agent.db"))
		if err != nil {
			t.Fatal(err)
		}
		var busy, log, checkpointed int
		err = connection.QueryRowContext(t.Context(), "PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &log, &checkpointed)
		closeErr := connection.Close()
		if err != nil || closeErr != nil || busy != 0 || log != 0 || checkpointed != 0 {
			t.Fatal("cannot establish empty receiving WAL before injection", busy, log, checkpointed, err, closeErr)
		}
	}
	result.FillErrorCode, err = fillDedicatedVolume(t.Context(), filler, total)
	if err != nil || result.FillErrorCode == 0 {
		t.Fatal("real receiver disk-full injection failed", err)
	}
	if scenario == "upload-folder" {
		releaseSmallVolumeHeadroom(t, spare)
	}
	_, finalizeErr := client.FinalizeUpload(t.Context(), session.ID)
	result.FailureObserved = finalizeErr != nil
	var api *nodeclient.HTTPError
	if finalizeErr == nil || !errors.As(finalizeErr, &api) || api.Code != "upload_not_confirmed" {
		t.Fatal("receiver did not reject full-volume finalization", finalizeErr)
	}
	result.ReceiverErrorCode = api.Code
	destination := filepath.Join(inbox, record.Target)
	if _, err := os.Stat(destination); !os.IsNotExist(err) {
		t.Fatal("receiver published during failed finalization", err)
	}
	if err := os.Remove(filler); err != nil {
		t.Fatal(err)
	}
	result.FreeAfter = waitSmallVolumeFree(t, filepath.Dir(dir), 16<<20)
	record, err = store.Upload(t.Context(), session.ID)
	if err != nil || record.State == "completed" || len(record.Confirmed) != len(m.Chunks) {
		t.Fatal("failed finalization lost original confirmation state", record.State, err)
	}
	result.ReceiverState, result.ConfirmedBefore = record.State, len(record.Confirmed)
	if scenario == "upload-folder" {
		partial := filepath.Join(inbox, record.Staging) + ".folder"
		if info, err := os.Stat(partial); err != nil || !info.IsDir() || folder.Verify(t.Context(), archive, partial) == nil {
			t.Fatal("expected incomplete receiving expansion", err)
		}
	}
	client.Close()
	agent.server.Close()
	if err := agent.app.Close(); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	// Fresh server and DB connection, same credentials and persisted upload ID.
	restarted := restartAgentFixture(t, agent)
	status, err := restarted.UploadStatus(t.Context(), session.ID)
	if err != nil || status.ID != session.ID || len(status.Confirmed) != len(m.Chunks) {
		t.Fatal("receiver restart did not retain confirmed upload", err)
	}
	result.ReceiverRetainedChunks = len(status.Confirmed)
	completed, err := restarted.FinalizeUpload(t.Context(), session.ID)
	if err != nil || completed.State != "completed" || completed.SHA256 != m.ContentID {
		t.Fatal("receiver did not finalize recovered content", completed, err)
	}
	if m.PayloadKind == "folder" {
		if err := folder.VerifyContent(t.Context(), archive, destination, m.ContentID); err != nil {
			t.Fatal(err)
		}
	} else if actual, err := os.ReadFile(destination); err != nil || !bytes.Equal(actual, data) {
		t.Fatal("receiver final independent bytes differ", err)
	}
	result.SHA256, result.Recovered = completed.SHA256, true
	return result
}

type memoryVolumeSource struct{ data []byte }

func (s *memoryVolumeSource) ReadRange(ctx context.Context, _ string, offset, length int64, w io.Writer) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	n, err := w.Write(s.data[offset : offset+length])
	return int64(n), err
}
func (*memoryVolumeSource) Close() error { return nil }

// Only generated staging/filler paths inside the verified dedicated volume
// reach this helper. Setting a sparse hole changes no confirmed prefix bytes.
func deallocateUnconfirmedSuffix(path string, offset, end int64) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	var returned uint32
	if err := windows.DeviceIoControl(windows.Handle(f.Fd()), windows.FSCTL_SET_SPARSE, nil, 0, nil, 0, &returned, nil); err != nil {
		return err
	}
	data := struct{ Offset, End int64 }{offset, end}
	if err := windows.DeviceIoControl(windows.Handle(f.Fd()), windows.FSCTL_SET_ZERO_DATA, (*byte)(unsafe.Pointer(&data)), uint32(unsafe.Sizeof(data)), nil, 0, &returned, nil); err != nil {
		return err
	}
	return f.Sync()
}

func isActualDiskFull(err error) bool {
	if errors.Is(err, windows.ERROR_DISK_FULL) || errors.Is(err, windows.ERROR_HANDLE_DISK_FULL) {
		return true
	}
	var sqliteError interface{ Code() int }
	return errors.As(err, &sqliteError) && sqliteError.Code()&255 == 13 // SQLITE_FULL
}

func fillDedicatedVolume(ctx context.Context, path string, capacity uint64) (uint32, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	buffer := bytes.Repeat([]byte{0xa5}, 1<<20)
	var written uint64
	var code uint32
	for _, quantum := range []int{1 << 20, 4096} {
		for {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
			n, e := f.Write(buffer[:quantum])
			written += uint64(n)
			if written > capacity {
				return 0, fmt.Errorf("volume identity changed: exceeded fixed capacity")
			}
			if e != nil {
				if errors.Is(e, windows.ERROR_DISK_FULL) {
					code = uint32(windows.ERROR_DISK_FULL)
				} else if errors.Is(e, windows.ERROR_HANDLE_DISK_FULL) {
					code = uint32(windows.ERROR_HANDLE_DISK_FULL)
				} else {
					return 0, e
				}
				break
			}
			if n != quantum {
				return 0, io.ErrShortWrite
			}
		}
	}
	if err := f.Sync(); err != nil && !isActualDiskFull(err) {
		return 0, err
	}
	remaining, err := filesystem.AvailableBytes(filepath.Dir(path))
	if err != nil || remaining >= 4096 {
		return 0, errors.New("dedicated volume not actually full to one cluster")
	}
	return code, f.Close()
}
