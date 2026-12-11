// Package policydecisions keeps the policy matches that the Claude Code
// PreToolUse hook records until glab minder audit sync uploads them to GitLab.
// Each session has a spool of JSON lines that the hook appends to. The sync
// claims the spool by renaming it, so that neither waits for the other, and a
// match the hook records during an upload goes to a new spool. The spools
// live in the policy-decisions folder of the state directory that callers
// fill with gaig.StateDir().
package policydecisions

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"gitlab.com/gitlab-org/cli/internal/dbg"
)

const (
	// maxBytes caps a session's spool, and Claim stops claiming once the
	// spools claimed for it hold as much, so that matches GitLab never
	// accepts cannot fill the disk. The last claim can pass the cap by a
	// whole spool, so a session keeps less than 3 times maxBytes, plus the
	// records of hooks or syncs that write or claim at once.
	maxBytes = 1 << 20

	spoolSuffix = ".jsonl"
	claimSuffix = ".claimed"

	// staleClaimAge is how long a claim stays with the sync that made it. A
	// sync holds its claim through rate-limit waits (maxRateLimitWaitPerRun in
	// audit/sync), so an older claim was left by a sync that failed or was
	// killed. A sync must give up its claim well before this age, or another
	// sync takes it over and posts the same records.
	staleClaimAge = time.Hour
)

var errFull = errors.New("the policy decision spool is full")

// sessionIDPattern keeps the file names of a session's spools inside the
// spool folder and apart from those of other sessions.
var sessionIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

// Record is a policy that matched a tool call.
type Record struct {
	EventID        string    `json:"event_id"`
	Time           time.Time `json:"time"`
	ToolUseID      string    `json:"tool_use_id,omitempty"`
	ToolName       string    `json:"tool_name"`
	Target         string    `json:"target"`
	FileOperation  string    `json:"file_operation,omitempty"`
	MCPServer      string    `json:"mcp_server,omitempty"`
	MCPTool        string    `json:"mcp_tool,omitempty"`
	PolicyID       uint64    `json:"policy_id"`
	PolicyVersion  int       `json:"policy_version"`
	PolicyName     string    `json:"policy_name"`
	Mode           string    `json:"mode"`
	Action         string    `json:"action,omitempty"`
	Decision       string    `json:"decision"`
	RuleIndex      int       `json:"rule_index"`
	Input          string    `json:"input,omitempty"`
	InputTruncated bool      `json:"input_truncated,omitempty"`
	// Host and PathWithNamespace name the GitLab project the tool call was
	// made in, whose GitLab session of the agent session gets the record.
	Host              string `json:"host,omitempty"`
	PathWithNamespace string `json:"path_with_namespace,omitempty"`
}

func dir(stateDir string) string {
	return filepath.Join(stateDir, "policy-decisions")
}

func spoolPath(stateDir, sessionID string) string {
	return filepath.Join(dir(stateDir), sessionID+spoolSuffix)
}

func checkSessionID(sessionID string) error {
	if !sessionIDPattern.MatchString(sessionID) {
		return fmt.Errorf("invalid session ID %q", sessionID)
	}
	return nil
}

// maxAppends bounds how often Append writes its records again after a sync
// claimed the spool it wrote to.
const maxAppends = 10

// Append adds records to the session's spool in a single write, so that the
// lines of hooks that run at once do not interleave. It writes nothing, and
// returns errFull, when the records would take the spool past maxBytes.
//
// A sync can claim the spool between Append opening and writing it, and may
// have read the claimed spool before the write. Append then writes the
// records again to the new spool. Records that the sync did read are posted
// twice. GitLab storage may drop the copy by its event ID, but streaming and
// the audit log get both.
func Append(stateDir, sessionID string, records []Record) error {
	if err := checkSessionID(sessionID); err != nil {
		return err
	}
	path := spoolPath(stateDir, sessionID)
	var lines bytes.Buffer
	for _, record := range records {
		line, err := json.Marshal(record) //nolint:forbidigo // writing to disk, not stdout
		if err != nil {
			return err
		}
		lines.Write(line)
		lines.WriteByte('\n')
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	for range maxAppends {
		claimed, err := appendTo(path, lines.Bytes())
		if err != nil || !claimed {
			return err
		}
	}
	return errors.New("a sync claimed the policy decision spool each time glab wrote to it")
}

// appendTo reports whether a sync claimed the spool, so that the records
// must go to the new one.
func appendTo(path string, data []byte) (bool, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return false, err
	}
	claimed, err := appendToFile(f, path, data)
	return claimed, errors.Join(err, f.Close())
}

// appendToFile checks whether f is still the spool at path before f is
// closed, because a spool created after the close could reuse its inode.
func appendToFile(f *os.File, path string, data []byte) (bool, error) {
	opened, err := f.Stat()
	if err != nil {
		return false, err
	}
	if opened.Size() > 0 {
		last := make([]byte, 1)
		if _, err := f.ReadAt(last, opened.Size()-1); err != nil {
			return false, err
		}
		// A write cut off by a full disk or a killed hook leaves a line
		// without its end, which would swallow the first record written next.
		if last[0] != '\n' {
			data = append([]byte{'\n'}, data...)
		}
	}
	if opened.Size()+int64(len(data)) > maxBytes {
		// A sync may have claimed the spool since it was opened.
		if claimed, err := movedFrom(path, opened); err != nil || claimed {
			return claimed, err
		}
		return false, errFull
	}
	if _, err := f.Write(data); err != nil {
		return false, err
	}
	return movedFrom(path, opened)
}

func movedFrom(path string, opened os.FileInfo) (bool, error) {
	current, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return !os.SameFile(opened, current), nil
}

// Claimed holds the records of a session's claimed spools.
type Claimed struct {
	Records []Record
	paths   []string
}

// Claim renames the session's spool aside, and returns its records along
// with those of the claims that syncs left without releasing, which it takes
// over. A claim younger than staleClaimAge is left to the sync uploading it,
// so that two syncs do not upload the same claim. It returns what it could
// read along with any error.
func Claim(stateDir, sessionID string) (Claimed, error) {
	return claimAt(stateDir, sessionID, time.Now())
}

func claimAt(stateDir, sessionID string, now time.Time) (Claimed, error) {
	if err := checkSessionID(sessionID); err != nil {
		return Claimed{}, err
	}
	spool := spoolPath(stateDir, sessionID)
	paths, claimedBytes, err := claimedPaths(spool)
	if err != nil {
		return Claimed{}, err
	}
	var errs []error
	var mine []string
	for _, path := range paths {
		// A claim dated well after now was made before the clock was set
		// back, and would otherwise wait until the clock caught up.
		if age := now.Sub(claimTime(spool, path)); age > -staleClaimAge && age < staleClaimAge {
			continue
		}
		// Renaming the claim takes it over: of two syncs that try at once,
		// one renames it and the other finds it gone.
		adopted := newClaimPath(spool, now)
		switch err := os.Rename(path, adopted); {
		case err == nil:
			mine = append(mine, adopted)
		case !errors.Is(err, fs.ErrNotExist):
			errs = append(errs, err)
		}
	}
	if claimedBytes < maxBytes {
		claim := newClaimPath(spool, now)
		switch err := os.Rename(spool, claim); {
		case err == nil:
			mine = append(mine, claim)
		case !errors.Is(err, fs.ErrNotExist):
			errs = append(errs, err)
		}
	}
	var claimed Claimed
	for _, path := range mine {
		records, err := readClaimed(path)
		if errors.Is(err, fs.ErrNotExist) {
			// Remove deleted the session's spools.
			continue
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		claimed.paths = append(claimed.paths, path)
		claimed.Records = append(claimed.Records, records...)
	}
	return claimed, errors.Join(errs...)
}

// newClaimPath names a claim after the time it was made, which a rename
// keeps, unlike the modification time it carries over from the spool. The
// random part keeps the claims of two syncs that claim at once apart, because
// a rename replaces the file it renames to.
func newClaimPath(spool string, now time.Time) string {
	return strings.TrimSuffix(spool, spoolSuffix) + "." + strconv.FormatInt(now.UnixNano(), 10) + "-" + rand.Text() + claimSuffix
}

// claimTime returns when the claim at path was made, or the zero time for a
// name it cannot read, so that such a claim is taken over rather than kept
// forever.
func claimTime(spool, path string) time.Time {
	name := strings.TrimPrefix(filepath.Base(path), strings.TrimSuffix(filepath.Base(spool), spoolSuffix)+".")
	name = strings.TrimSuffix(name, claimSuffix)
	nanos, _, _ := strings.Cut(name, "-")
	n, err := strconv.ParseInt(nanos, 10, 64)
	if err != nil {
		return time.Time{}
	}
	return time.Unix(0, n)
}

func claimedPaths(spool string) ([]string, int64, error) {
	entries, err := os.ReadDir(filepath.Dir(spool))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	prefix := strings.TrimSuffix(filepath.Base(spool), spoolSuffix) + "."
	var paths []string
	var size int64
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, claimSuffix) || entry.IsDir() {
			continue
		}
		info, err := entry.Info()
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, 0, err
		}
		paths = append(paths, filepath.Join(filepath.Dir(spool), name))
		size += info.Size()
	}
	slices.Sort(paths)
	return paths, size, nil
}

// readClaimed skips a line it cannot parse, which would otherwise stop every
// later upload of the session, and a last line without a newline, which a
// write in progress left and Append writes again.
func readClaimed(path string) ([]Record, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	complete := bytes.LastIndexByte(data, '\n') + 1
	var records []Record
	for line := range bytes.SplitSeq(data[:complete], []byte{'\n'}) {
		if len(line) == 0 {
			continue
		}
		var record Record
		if err := json.Unmarshal(line, &record); err != nil {
			dbg.Debugf("skipping a policy decision glab cannot read in %s: %v", path, err)
			continue
		}
		records = append(records, record)
	}
	return records, nil
}

// Release removes the claimed spools, once their records are uploaded.
func (c Claimed) Release() error {
	var errs []error
	for _, path := range c.paths {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Pending reports whether the session has records to upload. It reports true
// when it cannot tell, so that Claim reports the error.
func Pending(stateDir, sessionID string) bool {
	if !sessionIDPattern.MatchString(sessionID) {
		return false
	}
	spool := spoolPath(stateDir, sessionID)
	info, err := os.Stat(spool)
	switch {
	case err == nil && info.Size() > 0:
		return true
	case err != nil && !errors.Is(err, fs.ErrNotExist):
		return true
	}
	paths, _, err := claimedPaths(spool)
	return err != nil || len(paths) > 0
}

// Remove deletes the session's spool and its claimed spools. A session ID
// that Append refuses has none.
func Remove(stateDir, sessionID string) error {
	if !sessionIDPattern.MatchString(sessionID) {
		return nil
	}
	spool := spoolPath(stateDir, sessionID)
	paths, _, err := claimedPaths(spool)
	if err != nil {
		return err
	}
	var errs []error
	for _, path := range append(paths, spool) {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// RemoveStale deletes the spools last written before cutoff of the sessions
// for which keep returns false. Without it, the spools of sessions that no
// sync records would stay forever.
func RemoveStale(stateDir string, cutoff time.Time, keep func(sessionID string) bool) error {
	entries, err := os.ReadDir(dir(stateDir))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var errs []error
	for _, entry := range entries {
		sessionID, _, _ := strings.Cut(entry.Name(), ".")
		if entry.IsDir() || keep(sessionID) {
			continue
		}
		info, err := entry.Info()
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if info.ModTime().Before(cutoff) {
			if err := os.Remove(filepath.Join(dir(stateDir), entry.Name())); err != nil && !errors.Is(err, fs.ErrNotExist) {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}
