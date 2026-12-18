// Package taskproc records cooperative process ownership. It is not a sandbox:
// children which discard their environment remain unknown archive blockers.
package taskproc

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const EnvironmentKey = "NAXIA_PROCESS_SCOPE"

type Scope struct {
	Token     string    `json:"token"`
	TaskID    int64     `json:"task_id"`
	IntentID  int64     `json:"intent_id"`
	SessionID string    `json:"session_id"`
	CreatedAt time.Time `json:"created_at"`
}

type Process struct {
	PID        int    `json:"pid"`
	StartTicks uint64 `json:"start_ticks"`
	Name       string `json:"name"`
	TaskID     int64  `json:"task_id"`
	SessionID  string `json:"session_id,omitempty"`
	IntentID   int64  `json:"intent_id,omitempty"`
	token      string
}

type Registry struct{ Root string }

// Register persists before exposing the marker to a child. Records deliberately
// outlive sessions and application restarts; a shell exiting is not proof that
// its descendants have exited. They live outside archived task directories.
func (r *Registry) Register(taskID, intentID int64, sessionID string) ([]string, error) {
	if taskID <= 0 {
		return nil, fmt.Errorf("invalid process task id")
	}
	var nonce [32]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, err
	}
	s := Scope{Token: hex.EncodeToString(nonce[:]), TaskID: taskID, IntentID: intentID, SessionID: sessionID, CreatedAt: time.Now().UTC()}
	dir := filepath.Join(r.Root, strconv.FormatInt(taskID, 10))
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(s)
	if err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, s.Token+".json"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return nil, err
	}
	_, err = f.Write(raw)
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return nil, err
	}
	if closeErr != nil {
		return nil, closeErr
	}
	if err := syncDirectory(dir); err != nil {
		return nil, err
	}
	if err := syncDirectory(r.Root); err != nil {
		return nil, err
	}
	return []string{EnvironmentKey + "=" + s.Token}, nil
}

// openRecords pins the directory so cleanup never walks through a replaced
// path. Missing records are normal after a retry or for a task with no tools.
func (r *Registry) openRecords(taskID int64) (*os.Root, error) {
	if taskID <= 0 || r.Root == "" {
		return nil, fmt.Errorf("invalid process registry or task id")
	}
	dir := filepath.Join(r.Root, strconv.FormatInt(taskID, 10))
	var original os.FileInfo
	for _, path := range []string{r.Root, dir} {
		info, err := os.Lstat(path)
		if os.IsNotExist(err) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("unsafe process registry directory for task %d", taskID)
		}
		original = info
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	pinned, err := root.Stat(".")
	if err != nil || !os.SameFile(original, pinned) {
		root.Close()
		return nil, fmt.Errorf("process registry changed for task %d", taskID)
	}
	return root, nil
}

func (r *Registry) scopes(taskID int64) (map[string]Scope, error) {
	dir, err := r.openRecords(taskID)
	if err != nil || dir == nil {
		return nil, err
	}
	defer dir.Close()
	return readScopes(dir, taskID, false)
}

func readScopes(dir *os.Root, taskID int64, strict bool) (map[string]Scope, error) {
	entries, err := fs.ReadDir(dir.FS(), ".")
	if err != nil {
		return nil, err
	}
	out := make(map[string]Scope, len(entries))
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".json") && !strict {
			continue
		}
		info, err := dir.Lstat(e.Name())
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() || !strings.HasSuffix(e.Name(), ".json") {
			return nil, fmt.Errorf("unexpected registry entry for task %d", taskID)
		}
		raw, err := dir.ReadFile(e.Name())
		if err != nil {
			return nil, err
		}
		var s Scope
		if err = json.Unmarshal(raw, &s); err != nil {
			return nil, err
		}
		decoded, err := hex.DecodeString(s.Token)
		if err != nil || len(decoded) != 32 || s.TaskID != taskID || e.Name() != s.Token+".json" {
			return nil, fmt.Errorf("invalid process ownership record for task %d", taskID)
		}
		out[s.Token] = s
	}
	return out, nil
}

// Retire is only called after the logical deletion commits. Validate the
// entire set before unlinking anything. Never remove unfamiliar files.
func (r *Registry) Retire(ctx context.Context, taskID int64) error {
	dir, err := r.openRecords(taskID)
	if err != nil || dir == nil {
		return err
	}
	defer dir.Close()
	scopes, err := readScopes(dir, taskID, true)
	if err != nil {
		return err
	}
	if len(scopes) > 0 {
		live, err := listScopes(scopes, true)
		if err != nil {
			return err
		}
		if len(live) > 0 {
			return fmt.Errorf("task %d still owns %d live processes", taskID, len(live))
		}
	}
	for token := range scopes {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := dir.Remove(token + ".json"); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	original, err := dir.Stat(".")
	if err != nil {
		return err
	}
	path := filepath.Join(r.Root, strconv.FormatInt(taskID, 10))
	current, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !os.SameFile(original, current) {
		return fmt.Errorf("task %d process registry changed during cleanup", taskID)
	}
	return os.Remove(path) // fails if a new registration appeared
}
