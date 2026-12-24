// Copyright 2026 The gVisor Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package fuse

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/sentry/fsimpl/testutil"
	"gvisor.dev/gvisor/pkg/sentry/kernel/auth"
	"gvisor.dev/gvisor/pkg/sentry/ktime"
	"gvisor.dev/gvisor/pkg/sentry/vfs"
)

// fsyncDelay is how long the test FUSE server takes to answer FUSE_FSYNC.
const fsyncDelay = 300 * time.Millisecond

// handleFsync answers FUSE_FSYNC after fsyncDelay, optionally with an error.
func (s *testFUSEServer) handleFsync(hdr *linux.FUSEHeaderIn, payload []byte) []byte {
	var in linux.FUSEFsyncIn
	in.UnmarshalUnsafe(payload[:in.SizeBytes()])
	s.fsyncCount.Add(1)
	if in.FsyncFlags&linux.FUSE_FSYNC_FDATASYNC != 0 {
		s.fdatasyncCount.Add(1)
	}
	time.Sleep(fsyncDelay)
	if errno := s.fsyncErrno.Load(); errno != 0 {
		return s.replyError(hdr, -errno)
	}
	s.fsyncDone.Add(1)
	return s.replyOK(hdr)
}

// mountTestHostFUSE mounts a FUSE filesystem backed by the test server at
// /fusemnt and opens "testfile" from it.
func mountTestHostFUSE(t *testing.T) (*testutil.System, *testFUSEServer, *vfs.FileDescription, func()) {
	t.Helper()
	sys := setup(t)

	backDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(backDir, "testfile"), []byte("data\n"), 0644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET, 0)
	if err != nil {
		t.Fatalf("Socketpair: %v", err)
	}
	server := newTestFUSEServer(fds[1], backDir)
	serverDone := make(chan struct{})
	go server.serve(t, serverDone)

	fsopts := &filesystemOptions{
		maxActiveRequests: maxActiveRequestsDefault,
		maxRead:           65536,
	}
	conn, err := newFUSEConnectionOpts(fsopts)
	if err != nil {
		t.Fatalf("newFUSEConnectionOpts: %v", err)
	}
	hc := newHostConnection(conn, int32(fds[0]))
	conn.fuseConn = hc

	fs := &filesystem{
		opts:  fsopts,
		conn:  conn,
		clock: ktime.RealtimeClockFromContext(sys.Ctx),
	}
	fs.VFSFilesystem().Init(sys.VFS, &FilesystemType{}, fs)
	creds := auth.CredentialsFromContext(sys.Ctx)
	if err := hc.InitSend(creds, 1, true); err != nil {
		t.Fatalf("InitSend: %v", err)
	}
	root := fs.newRoot(sys.Ctx, creds, linux.ModeDirectory|0755)

	if err := sys.VFS.MkdirAt(sys.Ctx, creds, sys.PathOpAtRoot("/fusemnt"), &vfs.MkdirOptions{Mode: 0755}); err != nil {
		t.Fatalf("MkdirAt: %v", err)
	}
	mnt := sys.VFS.NewDisconnectedMount(fs.VFSFilesystem(), root.VFSDentry(), &vfs.MountOptions{})
	if err := sys.VFS.ConnectMountAt(sys.Ctx, creds, mnt, sys.PathOpAtRoot("/fusemnt")); err != nil {
		t.Fatalf("ConnectMountAt: %v", err)
	}

	fd, err := sys.VFS.OpenAt(sys.Ctx, creds, sys.PathOpAtRoot("/fusemnt/testfile"), &vfs.OpenOptions{Flags: linux.O_RDWR})
	if err != nil {
		t.Fatalf("OpenAt: %v", err)
	}

	cleanup := func() {
		fd.DecRef(sys.Ctx)
		unix.Shutdown(fds[1], unix.SHUT_RDWR)
		unix.Shutdown(fds[0], unix.SHUT_RDWR)
		<-serverDone
		unix.Close(fds[0])
		unix.Close(fds[1])
		sys.Destroy()
	}
	return sys, server, fd, cleanup
}

// TestFsyncWaitsForDaemonReply checks that fsync and fdatasync on a FUSE file
// do not return before the FUSE server has answered FUSE_FSYNC.
func TestFsyncWaitsForDaemonReply(t *testing.T) {
	sys, server, fd, cleanup := mountTestHostFUSE(t)
	defer cleanup()
	start := time.Now()
	if err := fd.Sync(sys.Ctx); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if elapsed := time.Since(start); elapsed < fsyncDelay {
		t.Errorf("fsync returned after %v, before the daemon answered (delay %v)", elapsed, fsyncDelay)
	}
	if got := server.fsyncDone.Load(); got != 1 {
		t.Errorf("fsync returned with %d completed FUSE_FSYNC replies, want 1", got)
	}

	start = time.Now()
	if err := fd.SyncData(sys.Ctx); err != nil {
		t.Fatalf("SyncData: %v", err)
	}
	if elapsed := time.Since(start); elapsed < fsyncDelay {
		t.Errorf("fdatasync returned after %v, before the daemon answered (delay %v)", elapsed, fsyncDelay)
	}
	if got := server.fdatasyncCount.Load(); got != 1 {
		t.Errorf("fdatasync sent %d FUSE_FSYNC requests with FUSE_FSYNC_FDATASYNC, want 1", got)
	}
	if got := server.fsyncDone.Load(); got != 2 {
		t.Errorf("fdatasync returned with %d completed FUSE_FSYNC replies, want 2", got)
	}
}

// TestFsyncReturnsDaemonError checks that an error reported by the FUSE server
// for FUSE_FSYNC is returned to the caller, while ENOSYS is treated as success.
func TestFsyncReturnsDaemonError(t *testing.T) {
	sys, server, fd, cleanup := mountTestHostFUSE(t)
	defer cleanup()

	server.fsyncErrno.Store(int32(unix.EIO))
	if err := fd.Sync(sys.Ctx); !linuxerr.Equals(linuxerr.EIO, err) {
		t.Errorf("Sync with daemon EIO: got %v, want EIO", err)
	}

	server.fsyncErrno.Store(int32(unix.ENOSYS))
	if err := fd.Sync(sys.Ctx); err != nil {
		t.Errorf("Sync with daemon ENOSYS: got %v, want nil", err)
	}
}
