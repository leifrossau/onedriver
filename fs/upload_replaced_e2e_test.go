package fs

// Tests for uploads of items that were replaced or deleted while their upload
// was queued or running (atomic saves: write a temp file, rename it over the
// target), and for the failed upload error state.

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jstaf/onedriver/fs/status"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// collectNotifications records the notifications of a filesystem.
func collectNotifications(t *testing.T, f *Filesystem) func() []status.Notification {
	t.Helper()
	var mu sync.Mutex
	var got []status.Notification
	cancel := f.Subscribe(func(n status.Notification) {
		mu.Lock()
		got = append(got, n)
		mu.Unlock()
	})
	t.Cleanup(cancel)
	return func() []status.Notification {
		mu.Lock()
		defer mu.Unlock()
		return append([]status.Notification(nil), got...)
	}
}

// Regression: an app saving with "write index.tmp-write, rename it over
// index.html" over and over (with slow uploads) left the replaced versions'
// uploads running; they failed with 404 itemNotFound, were dropped after five
// retries and put the mount into the error state for good.
func TestAtomicSaveRepeatedly(t *testing.T) {
	t.Parallel()
	const remoteDir = "/e2e_atomic_save"
	// The real delta poll is slow; without it nothing but the rename itself
	// can tell the filesystem that the replaced item is gone.
	mock.Mkdir(remoteDir)
	mnt, f, unmount := mountMockAtOpts(t, filepath.Join(testDBLoc, "e2e_"+t.Name()), false)
	t.Cleanup(unmount)
	dir := filepath.Join(mnt, remoteDir)
	notifications := collectNotifications(t, f)
	// Uploads by ID of the renamed temp file (whose path is index.html by the
	// time they reach the server) are slow, so the next save has replaced
	// that item when the request is looked up: 404 itemNotFound.
	mock.SetUploadDelay(remoteDir+"/index.html", 3*time.Second)
	defer mock.SetUploadDelay(remoteDir+"/index.html", 0)

	target := filepath.Join(dir, "index.html")
	last := ""
	for i := 0; i < 4; i++ {
		last = fmt.Sprintf("<html>save number %d</html>", i)
		tmp := filepath.Join(dir, "index.tmp-write")
		// write, fsync, write the rest and close: the second flush queues
		// another upload of the temp file, which the rename keeps pending
		fd, err := os.Create(tmp)
		require.NoError(t, err)
		half := len(last) / 2
		_, err = fd.WriteString(last[:half])
		require.NoError(t, err)
		require.NoError(t, fd.Sync())
		_, err = fd.WriteString(last[half:])
		require.NoError(t, err)
		require.NoError(t, fd.Close())
		require.NoError(t, os.Rename(tmp, target))
		// longer than the upload loop's tick, so the sessions start
		time.Sleep(2300 * time.Millisecond)
	}

	assert.Eventually(t, func() bool {
		got, _ := mock.ContentPath(remoteDir + "/index.html")
		return string(got) == last && f.Status().PendingUploads == 0
	}, 90*time.Second, 200*time.Millisecond, "the last save was not uploaded")

	assert.Equal(t, []string{"index.html"}, mock.List(remoteDir), "orphaned temp files on the server")
	for _, n := range notifications() {
		assert.NotEqual(t, status.KindUploadFailed, n.Kind, n.Message)
	}
	st := f.Status()
	assert.False(t, st.HasError, st.LastError)
	assert.Equal(t, "idle", st.State())
	assert.Empty(t, f.FailedUploads())
	assert.Equal(t, uint32(0), st.PendingUploads)
	assert.Empty(t, f.Transfers(), "transfers of replaced items must be forgotten")
	local, err := os.ReadFile(target)
	require.NoError(t, err)
	assert.Equal(t, last, string(local))
}

// An upload that gets 404 for an item that still exists locally (the server
// copy was deleted behind our back) creates the item again by name.
func TestUploadNotFoundRecreatesByName(t *testing.T) {
	t.Parallel()
	const remoteDir = "/e2e_upload_404"
	// without the delta loop, which would apply the server-side deletion
	mock.Mkdir(remoteDir)
	mnt, f, unmount := mountMockAtOpts(t, filepath.Join(testDBLoc, "e2e_"+t.Name()), false)
	t.Cleanup(unmount)
	dir := filepath.Join(mnt, remoteDir)
	notifications := collectNotifications(t, f)
	fname := filepath.Join(dir, "doc.txt")
	remote := remoteDir + "/doc.txt"

	require.NoError(t, os.WriteFile(fname, []byte("v1"), 0644))
	require.Eventually(t, func() bool {
		got, _ := mock.ContentPath(remote)
		return string(got) == "v1" && f.Status().PendingUploads == 0
	}, 20*time.Second, 100*time.Millisecond)

	// hold the next upload at the server, delete the item there, release
	oldID := mock.ID(remote)
	mock.PauseUploads(remote)
	require.NoError(t, os.WriteFile(fname, []byte("v2"), 0644))
	require.Eventually(t, func() bool {
		for _, r := range mock.Requests() {
			if strings.HasPrefix(r, "PUT ") && strings.Contains(r, oldID) {
				return true
			}
		}
		return false
	}, 10*time.Second, 20*time.Millisecond)
	mock.Delete(oldID)
	mock.ResumeUploads(remote)

	assert.Eventually(t, func() bool {
		got, ok := mock.ContentPath(remote)
		return ok && string(got) == "v2"
	}, 30*time.Second, 200*time.Millisecond, "the item was not created again")
	assert.Eventually(t, func() bool { return f.Status().PendingUploads == 0 },
		20*time.Second, 100*time.Millisecond)
	assert.False(t, f.Status().HasError)
	for _, n := range notifications() {
		assert.NotEqual(t, status.KindUploadFailed, n.Kind, n.Message)
	}
}

func TestFailedUploadRetryAndClear(t *testing.T) {
	t.Parallel()
	const remoteDir = "/e2e_failed_retry"
	dir, f := mountMockFS(t, remoteDir)
	fname := filepath.Join(dir, "bad.txt")
	remote := remoteDir + "/bad.txt"

	mock.FailUploads(remote, 400)
	defer mock.StopFailingUploads(remote)
	require.NoError(t, os.WriteFile(fname, []byte("content"), 0644))
	require.Eventually(t, func() bool { return len(f.FailedUploads()) == 1 },
		90*time.Second, 200*time.Millisecond, "the upload was never dropped")
	assert.Equal(t, []string{"e2e_failed_retry/bad.txt"}, f.FailedUploads())
	st := f.Status()
	assert.True(t, st.HasError)
	assert.Equal(t, "error", st.State())
	assert.Contains(t, st.LastError, "bad.txt")

	// dismissing clears the error, the file stays modified
	f.ClearError()
	st = f.Status()
	assert.False(t, st.HasError)
	assert.Empty(t, st.LastError)
	assert.Empty(t, f.FailedUploads())
	assert.Equal(t, "modified", getState(t, fname))

	// fail again, then retry once the server accepts uploads
	require.NoError(t, os.WriteFile(fname, []byte("content 2"), 0644))
	require.Eventually(t, func() bool { return len(f.FailedUploads()) == 1 },
		90*time.Second, 200*time.Millisecond)
	mock.StopFailingUploads(remote)
	f.RetryFailed()
	assert.Eventually(t, func() bool {
		got, ok := mock.ContentPath(remote)
		return ok && string(got) == "content 2"
	}, 30*time.Second, 200*time.Millisecond, "retry did not upload")
	assert.Eventually(t, func() bool {
		st := f.Status()
		return !st.HasError && st.PendingUploads == 0
	}, 20*time.Second, 100*time.Millisecond)
	assert.Empty(t, f.FailedUploads())
}

func TestFailedUploadClearsWhenDeleted(t *testing.T) {
	t.Parallel()
	const remoteDir = "/e2e_failed_delete"
	dir, f := mountMockFS(t, remoteDir)

	mock.FailUploads(remoteDir+"/bad.txt", 400)
	defer mock.StopFailingUploads(remoteDir + "/bad.txt")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "bad.txt"), []byte("content"), 0644))
	require.Eventually(t, func() bool { return len(f.FailedUploads()) == 1 },
		90*time.Second, 200*time.Millisecond)
	assert.Equal(t, "error", f.Status().State())

	require.NoError(t, os.Remove(filepath.Join(dir, "bad.txt")))
	assert.Eventually(t, func() bool {
		st := f.Status()
		return !st.HasError && st.LastError == ""
	}, 10*time.Second, 100*time.Millisecond)
	assert.Empty(t, f.FailedUploads())
}
