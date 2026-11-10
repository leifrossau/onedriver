package fs

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
	onedriverdbus "github.com/jstaf/onedriver/fs/dbus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// RetryFailed, ClearError and FailedUploads over D-Bus.
func TestDBusFailedUploads(t *testing.T) {
	t.Parallel()
	const remoteDir = "/e2e_dbus_failed"
	addr := startPrivateBus(t)
	dir, cache := mountMockFS(t, remoteDir)
	mnt := strings.TrimSuffix(dir, remoteDir)
	svc, err := onedriverdbus.Start(busConn(t, addr), mnt, cache)
	require.NoError(t, err)
	t.Cleanup(svc.Close)

	obj := busConn(t, addr).Object(svc.Name(), onedriverdbus.ObjectPath)
	call := func(method string, args ...interface{}) *dbus.Call {
		return obj.Call(onedriverdbus.Interface+"."+method, 0, args...)
	}
	getStatus := func() map[string]dbus.Variant {
		var st map[string]dbus.Variant
		require.NoError(t, call("GetStatus").Store(&st))
		return st
	}
	failed := func() []string {
		var paths []string
		require.NoError(t, call("GetFailedUploads").Store(&paths))
		return paths
	}
	assert.Empty(t, failed())
	assert.Equal(t, []string{}, getStatus()["FailedUploads"].Value())

	remote := remoteDir + "/bad.txt"
	mock.FailUploads(remote, 400)
	defer mock.StopFailingUploads(remote)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "bad.txt"), []byte("data"), 0644))
	require.Eventually(t, func() bool { return len(failed()) == 1 },
		90*time.Second, 200*time.Millisecond, "the upload was never dropped")
	st := getStatus()
	assert.Equal(t, "error", st["State"].Value())
	assert.Equal(t, []string{"e2e_dbus_failed/bad.txt"}, st["FailedUploads"].Value())
	assert.Contains(t, st["LastError"].Value(), "bad.txt")

	// dismiss: the state recovers, nothing is uploaded
	require.NoError(t, call("ClearError").Err)
	st = getStatus()
	assert.NotEqual(t, "error", st["State"].Value())
	assert.Equal(t, "", st["LastError"].Value())
	assert.Empty(t, failed())

	// fail again, then retry over D-Bus
	require.NoError(t, os.WriteFile(filepath.Join(dir, "bad.txt"), []byte("data 2"), 0644))
	require.Eventually(t, func() bool { return len(failed()) == 1 },
		90*time.Second, 200*time.Millisecond)
	mock.StopFailingUploads(remote)
	require.NoError(t, call("RetryFailed").Err)
	assert.Eventually(t, func() bool {
		got, ok := mock.ContentPath(remote)
		return ok && string(got) == "data 2" && getStatus()["State"].Value() == "idle"
	}, 30*time.Second, 200*time.Millisecond)
	assert.Empty(t, failed())
}
