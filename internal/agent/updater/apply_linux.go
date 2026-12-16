//go:build linux

package updater

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
)

// CheckDiskSpace checks via statfs(2) that dir has at least requiredBytes
// available to unprivileged callers (Bavail * Bsize).
func CheckDiskSpace(dir string, requiredBytes int64) error {
	if requiredBytes <= 0 {
		return nil
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return fmt.Errorf("statfs %q: %w", dir, err)
	}
	if st.Bsize <= 0 {
		return nil
	}
	avail := uint64(st.Bavail) * uint64(st.Bsize)
	if avail < uint64(requiredBytes) {
		return fmt.Errorf("%w: available=%d bytes, required=%d bytes", ErrInsufficientDiskSpace, avail, requiredBytes)
	}
	return nil
}

// AtomicReplace performs the Linux same-partition atomic binary replacement:
//  1. Captures original mode/uid/gid and computes from_binary_sha256 of BinPath;
//  2. Creates zero-gap .bak backup in binDir (os.Link -> .bak.tmp -> os.Rename,
//     falling back to copy+fsync -> os.Rename) and fsyncs binDir;
//  3. Applies inherited mode/uid/gid to TmpPath and fsyncs TmpPath;
//  4. Atomically writes stateDir/.apis-agent-upgrade-state.json (0600 + fsync)
//     STRICTLY BEFORE os.Rename(TmpPath, BinPath);
//  5. Atomically renames TmpPath -> BinPath and fsyncs binDir (rolling back
//     upgrade-state.json if rename fails).
func AtomicReplace(params ReplaceParams) error {
	realPath, err := filepath.EvalSymlinks(params.BinPath)
	if err != nil || realPath == "" {
		realPath = params.BinPath
	}
	binDir := filepath.Dir(realPath)
	bakPath := realPath + BackupSuffix

	origMode, origUID, origGID, hasOwner, err := captureBinaryAttrs(realPath)
	if err != nil {
		return fmt.Errorf("inspect current binary %q: %w", realPath, err)
	}

	fromBinSHA, _, err := sha256FileHex(realPath, 0)
	if err != nil {
		return fmt.Errorf("hash current binary %q: %w", realPath, err)
	}

	if err := createZeroGapBackup(realPath, bakPath, params.UpgradeID, origMode, origUID, origGID, hasOwner); err != nil {
		return fmt.Errorf("backup current binary to %q: %w", bakPath, err)
	}
	_ = syncDir(binDir)

	if err := applyBinaryAttrsAndSync(params.TmpPath, origMode, origUID, origGID, hasOwner); err != nil {
		return fmt.Errorf("prepare new binary %q: %w", params.TmpPath, err)
	}

	state := UpgradeState{
		UpgradeID:        params.UpgradeID,
		FromVersion:      params.FromVersion,
		FromBinarySHA256: fromBinSHA,
		TargetVersion:    params.TargetVersion,
		TargetSHA256:     params.TargetSHA256,
		BinPath:          realPath,
		BakPath:          bakPath,
		DeadlineUnixMs:   params.DeadlineUnixMs,
		MaxBootAttempts:  params.MaxBootAttempts,
		BootAttempts:     0,
	}
	statePath := filepath.Join(params.StateDir, StateFileName)
	if err := writeJSONAtomic(statePath, state, 0o600); err != nil {
		return fmt.Errorf("persist upgrade state %q: %w", statePath, err)
	}

	if err := os.Rename(params.TmpPath, realPath); err != nil {
		_ = os.Remove(statePath)
		_ = syncDir(params.StateDir)
		return fmt.Errorf("atomic rename %q -> %q: %w", params.TmpPath, realPath, err)
	}
	_ = syncDir(binDir)
	return nil
}

func captureBinaryAttrs(path string) (mode os.FileMode, uid, gid int, hasOwner bool, err error) {
	info, err := os.Lstat(path)
	if err != nil {
		return 0, 0, 0, false, err
	}
	mode = info.Mode().Perm()
	if mode&0o111 == 0 {
		mode = 0o755
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st != nil {
		uid = int(st.Uid)
		gid = int(st.Gid)
		hasOwner = true
	}
	return mode, uid, gid, hasOwner, nil
}

func createZeroGapBackup(realPath, bakPath, upgradeID string, mode os.FileMode, uid, gid int, hasOwner bool) error {
	suffix, err := randomHex8()
	if err != nil {
		suffix = "0"
	}
	bakTmp := fmt.Sprintf("%s.tmp.%s.%s", bakPath, upgradeID, suffix)
	_ = os.Remove(bakTmp)

	if err := os.Link(realPath, bakTmp); err == nil {
		if rerr := os.Rename(bakTmp, bakPath); rerr != nil {
			_ = os.Remove(bakTmp)
			return rerr
		}
		return nil
	}

	// Fallback when underlying filesystem does not support hard links: copy + fsync + atomic rename.
	src, err := os.Open(realPath)
	if err != nil {
		return err
	}
	defer src.Close()

	dst, err := os.OpenFile(bakTmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(bakTmp)
		}
	}()

	if _, err := io.Copy(dst, src); err != nil {
		_ = dst.Close()
		return err
	}
	if err := dst.Chmod(mode); err != nil {
		_ = dst.Close()
		return err
	}
	if hasOwner {
		_ = dst.Chown(uid, gid)
	}
	if err := dst.Sync(); err != nil {
		_ = dst.Close()
		return err
	}
	if err := dst.Close(); err != nil {
		return err
	}
	if err := os.Rename(bakTmp, bakPath); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func applyBinaryAttrsAndSync(path string, mode os.FileMode, uid, gid int, hasOwner bool) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	if err := f.Chmod(mode); err != nil {
		_ = f.Close()
		return err
	}
	if hasOwner {
		// Best-effort ownership inheritance (may return EPERM for non-root owner matching current euid).
		_ = f.Chown(uid, gid)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func syncDir(dir string) error {
	if dir == "" {
		return nil
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	err = d.Sync()
	_ = d.Close()
	return err
}

func configurePreflightCmd(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func killPreflightCmd(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil || cmd.Process.Pid <= 0 {
		return
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
}
