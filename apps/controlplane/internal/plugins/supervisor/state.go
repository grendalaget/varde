package supervisor

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"

	"github.com/grendalaget/varde/apps/controlplane/internal/store"
)

const (
	maxPluginStateBytes = 8 << 20
	pluginStateAAD      = "installed-plugin-state:"
)

var errPluginStateTooLarge = errors.New("plugin state exceeds the 8 MiB snapshot limit")

type pluginState struct {
	digest        string
	generation    int64
	oversized     bool
	markerPending bool
	needsRestore  bool
}

func (s *Supervisor) restorePluginState(ctx context.Context, id, dir string) (*pluginState, error) {
	if !s.isLeader() {
		return nil, errors.New("cannot restore plugin state off the primary control plane")
	}
	saved, err := s.opts.Store.InstalledPluginState(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return &pluginState{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("load snapshot: %w", err)
	}
	local, localErr := snapshotPluginState(dir)
	if localErr == nil && pluginStateDigest(local) == saved.Digest {
		return syncedPluginState(dir, saved)
	}
	marker, err := os.ReadFile(dir + ".synced")
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read plugin state marker: %w", err)
	}
	if string(marker) == strconv.FormatInt(saved.Generation, 10) {
		return &pluginState{digest: saved.Digest, generation: saved.Generation}, nil
	}
	if localErr != nil && !errors.Is(localErr, errPluginStateTooLarge) {
		return nil, fmt.Errorf("inspect local state: %w", localErr)
	}
	sealed, err := s.opts.Secrets.Open(saved.SealedArchive, pluginStateAAD+id)
	if err != nil {
		return nil, fmt.Errorf("open snapshot: %w", err)
	}
	archive, err := base64.StdEncoding.DecodeString(sealed)
	if err != nil {
		return nil, fmt.Errorf("decode snapshot: %w", err)
	}
	if !s.isLeader() {
		return nil, errors.New("cannot restore plugin state off the primary control plane")
	}
	if err := replacePluginState(dir, archive, saved.Digest); err != nil {
		return nil, err
	}
	return syncedPluginState(dir, saved)
}

func syncedPluginState(dir string, saved *store.InstalledPluginState) (*pluginState, error) {
	if err := writePluginStateMarker(dir, saved.Generation); err != nil {
		return nil, fmt.Errorf("record restored plugin state: %w", err)
	}
	return &pluginState{digest: saved.Digest, generation: saved.Generation}, nil
}

func writePluginStateMarker(dir string, generation int64) error {
	temp, err := os.CreateTemp(filepath.Dir(dir), ".state-sync-")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(temp.Name()) }()
	_, writeErr := temp.WriteString(strconv.FormatInt(generation, 10))
	if err := errors.Join(writeErr, temp.Close()); err != nil {
		return err
	}
	return os.Rename(temp.Name(), dir+".synced")
}

func (s *Supervisor) persistPluginState(ctx context.Context, id, dir string, state *pluginState) {
	if ctx.Err() != nil || state.needsRestore || !s.isLeader() {
		return
	}
	raw, err := snapshotPluginState(dir)
	if errors.Is(err, errPluginStateTooLarge) {
		if !state.oversized && s.isLeader() {
			s.opts.Log.Error("snapshot plugin state", "plugin", id, "error", err)
			if err := s.opts.Store.UpdateInstalledPluginStateError(ctx, id, "", errPluginStateTooLarge.Error()); err != nil {
				s.opts.Log.Error("record plugin state error", "plugin", id, "error", err)
			} else {
				state.oversized = true
			}
		}
		return
	}
	if err != nil {
		s.opts.Log.Error("snapshot plugin state", "plugin", id, "error", err)
		return
	}
	digest := pluginStateDigest(raw)
	if digest != state.digest {
		if err := s.savePluginState(ctx, id, digest, raw, state.generation); err != nil {
			if errors.Is(err, store.ErrConflict) {
				state.digest = ""
				state.generation = 0
				state.markerPending = false
				state.needsRestore = true
				err = fmt.Errorf("snapshot changed since last sync: %w", err)
			}
			s.opts.Log.Error("save plugin state", "plugin", id, "error", err)
			return
		}
		state.digest = digest
		state.generation++
		state.markerPending = true
	}
	if state.markerPending {
		if err := writePluginStateMarker(dir, state.generation); err != nil {
			s.opts.Log.Error("record saved plugin state", "plugin", id, "error", err)
		} else {
			state.markerPending = false
		}
	}
	if state.oversized && s.isLeader() {
		if err := s.opts.Store.UpdateInstalledPluginStateError(ctx, id, errPluginStateTooLarge.Error(), ""); err != nil {
			s.opts.Log.Error("clear plugin state error", "plugin", id, "error", err)
		} else {
			state.oversized = false
		}
	}
}

func (state *pluginState) errorMessage() string {
	if state.oversized {
		return errPluginStateTooLarge.Error()
	}
	return ""
}

func (s *Supervisor) savePluginState(ctx context.Context, id, digest string, raw []byte, expectedGeneration int64) error {
	var compressed bytes.Buffer
	zw := gzip.NewWriter(&compressed)
	if _, err := zw.Write(raw); err != nil {
		return fmt.Errorf("compress snapshot: %w", err)
	}
	if err := zw.Close(); err != nil {
		return fmt.Errorf("finish snapshot compression: %w", err)
	}
	sealed, err := s.opts.Secrets.Seal(base64.StdEncoding.EncodeToString(compressed.Bytes()), pluginStateAAD+id)
	if err != nil {
		return fmt.Errorf("seal snapshot: %w", err)
	}
	if !s.isLeader() {
		return errors.New("cannot save plugin state off the primary control plane")
	}
	return s.opts.Store.SetInstalledPluginState(ctx, &store.InstalledPluginState{
		PluginID: id, SealedArchive: sealed, Digest: digest, UpdatedAt: s.opts.Store.NowMs(),
	}, expectedGeneration)
}

type pluginStateBuffer struct {
	buf bytes.Buffer
}

func (b *pluginStateBuffer) Write(p []byte) (int, error) {
	if len(p) > maxPluginStateBytes-b.buf.Len() {
		return 0, errPluginStateTooLarge
	}
	return b.buf.Write(p)
}

func snapshotPluginState(dir string) ([]byte, error) {
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, errors.New("plugin state path is not a directory")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	opened, err := root.Stat(".")
	if err != nil {
		return nil, err
	}
	if !os.SameFile(info, opened) {
		return nil, errors.New("state directory was replaced during snapshot")
	}
	var files []string
	if err := fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.Type().IsRegular() {
			if len(files) >= maxPluginStateBytes/512 {
				return errPluginStateTooLarge
			}
			files = append(files, name)
		}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("walk state directory: %w", err)
	}
	slices.Sort(files)
	var archive pluginStateBuffer
	tw := tar.NewWriter(&archive)
	for _, name := range files {
		if err := writePluginStateFile(tw, root, name); err != nil {
			return nil, fmt.Errorf("snapshot state file %q: %w", name, err)
		}
	}
	if err := tw.Close(); err != nil {
		return nil, fmt.Errorf("finish state archive: %w", err)
	}
	return archive.buf.Bytes(), nil
}

func writePluginStateFile(tw *tar.Writer, root *os.Root, name string) error {
	local, err := filepath.Localize(name)
	if err != nil {
		return err
	}
	want, err := root.Lstat(local)
	if err != nil {
		return err
	}
	if !want.Mode().IsRegular() {
		return nil
	}
	file, err := root.Open(local)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(want, info) {
		return errors.New("state file was replaced during snapshot")
	}
	if info.Size() > maxPluginStateBytes {
		return errPluginStateTooLarge
	}
	if err := tw.WriteHeader(&tar.Header{
		Name: name, Typeflag: tar.TypeReg, Mode: int64(info.Mode().Perm()), Size: info.Size(),
	}); err != nil {
		return err
	}
	if _, err := io.CopyN(tw, file, info.Size()); err != nil {
		return fmt.Errorf("copy state file: %w", err)
	}
	after, err := file.Stat()
	if err != nil {
		return err
	}
	if after.Size() != info.Size() || !after.ModTime().Equal(info.ModTime()) {
		return errors.New("state file changed during snapshot")
	}
	return nil
}

func pluginStateDigest(raw []byte) string {
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:])
}

func replacePluginState(dir string, compressed []byte, digest string) error {
	zr, err := gzip.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return fmt.Errorf("read compressed snapshot: %w", err)
	}
	defer func() { _ = zr.Close() }()
	raw, err := io.ReadAll(io.LimitReader(zr, maxPluginStateBytes+1))
	if err != nil {
		return fmt.Errorf("decompress snapshot: %w", err)
	}
	if len(raw) > maxPluginStateBytes {
		return errPluginStateTooLarge
	}
	if pluginStateDigest(raw) != digest {
		return errors.New("plugin state archive digest mismatch")
	}

	work, err := os.MkdirTemp(filepath.Dir(dir), ".state-restore-")
	if err != nil {
		return fmt.Errorf("stage restored state: %w", err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(work)
		}
	}()
	staged := filepath.Join(work, "new")
	if err := os.Mkdir(staged, 0o700); err != nil {
		return fmt.Errorf("create staged state directory: %w", err)
	}
	if err := extractPluginState(staged, tar.NewReader(bytes.NewReader(raw))); err != nil {
		return err
	}
	backup := filepath.Join(work, "old")
	if err := os.Rename(dir, backup); err != nil {
		return fmt.Errorf("move previous plugin state: %w", err)
	}
	if err := os.Rename(staged, dir); err != nil {
		if rollbackErr := os.Rename(backup, dir); rollbackErr != nil {
			cleanup = false
			err = errors.Join(err, fmt.Errorf("recover previous state from %q: %w", backup, rollbackErr))
		}
		return fmt.Errorf("replace plugin state: %w", err)
	}
	return nil
}

func extractPluginState(dir string, archive *tar.Reader) error {
	for {
		header, err := archive.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read state archive: %w", err)
		}
		name, err := filepath.Localize(header.Name)
		if err != nil || name == "." || header.Typeflag != tar.TypeReg {
			return fmt.Errorf("invalid plugin state archive entry %q", header.Name)
		}
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return fmt.Errorf("create restored state directory: %w", err)
		}
		if err := restorePluginStateFile(path, archive, fs.FileMode(header.Mode).Perm()); err != nil {
			return fmt.Errorf("restore state file %q: %w", header.Name, err)
		}
	}
}

func restorePluginStateFile(path string, archive io.Reader, mode fs.FileMode) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(file, archive)
	if err := errors.Join(copyErr, file.Close()); err != nil {
		return err
	}
	return os.Chmod(path, mode)
}
