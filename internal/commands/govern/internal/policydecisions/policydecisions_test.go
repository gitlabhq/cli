//go:build !integration

package policydecisions

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	gosync "sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const session = "4f1c2a3b-5d6e-4f70-8a9b-0c1d2e3f4a5b"

func record(id string) Record {
	return Record{
		EventID:           id,
		Time:              time.Date(2026, 11, 18, 10, 0, 0, 0, time.UTC),
		ToolUseID:         "toolu_" + id,
		ToolName:          "Bash",
		Target:            "command",
		PolicyID:          12,
		PolicyName:        "No publishing",
		Mode:              "enforce",
		Action:            "block",
		Decision:          "deny",
		Input:             "npm publish",
		Host:              "gitlab.example.com",
		PathWithNamespace: "acme/api",
	}
}

func eventIDs(records []Record) []string {
	ids := make([]string, 0, len(records))
	for _, r := range records {
		ids = append(ids, r.EventID)
	}
	return ids
}

func claim(t *testing.T, stateDir string) Claimed {
	t.Helper()
	claimed, err := Claim(stateDir, session)
	require.NoError(t, err)
	return claimed
}

func TestAppend_ThenClaimReturnsTheRecords(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()

	require.NoError(t, Append(stateDir, session, []Record{record("a"), record("b")}))
	require.NoError(t, Append(stateDir, session, []Record{record("c")}))

	claimed := claim(t, stateDir)
	require.Len(t, claimed.Records, 3)
	assert.Equal(t, record("a"), claimed.Records[0])
	assert.Equal(t, record("b"), claimed.Records[1])
	assert.Equal(t, record("c"), claimed.Records[2])
}

func TestAppend_KeepsTheSpoolPrivate(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no Unix permissions")
	}
	stateDir := t.TempDir()

	require.NoError(t, Append(stateDir, session, []Record{record("a")}))

	folder, err := os.Stat(filepath.Join(stateDir, "policy-decisions"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), folder.Mode().Perm())
	spool, err := os.Stat(filepath.Join(stateDir, "policy-decisions", session+".jsonl"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), spool.Mode().Perm())
}

func TestAppend_RefusesSessionIDsThatAreNotFileNames(t *testing.T) {
	t.Parallel()

	for _, sessionID := range []string{"", "../escape", "a/b", `a\b`, "a.b", strings.Repeat("a", 129)} {
		t.Run(sessionID, func(t *testing.T) {
			t.Parallel()
			stateDir := t.TempDir()

			require.Error(t, Append(stateDir, sessionID, []Record{record("a")}))
			assert.NoDirExists(t, filepath.Join(stateDir, "policy-decisions"))
			assert.False(t, Pending(stateDir, sessionID))
			require.NoError(t, Remove(stateDir, sessionID))
		})
	}
}

func TestAppend_WritesNothingToAFullSpool(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	path := filepath.Join(stateDir, "policy-decisions", session+".jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	full := []byte(strings.Repeat("x", maxBytes-1) + "\n")
	require.NoError(t, os.WriteFile(path, full, 0o600))

	require.ErrorIs(t, Append(stateDir, session, []Record{record("a")}), errFull)

	written, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, full, written)
}

func TestAppend_KeepsTheSpoolWithinTheCap(t *testing.T) {
	t.Parallel()
	line, err := json.Marshal(record("a"))
	require.NoError(t, err)
	recordBytes := len(line) + 1

	tests := []struct {
		name    string
		spool   string
		wantErr error
	}{
		{name: "a record that ends the spool at the cap", spool: strings.Repeat("x", maxBytes-recordBytes-1) + "\n"},
		{name: "a record one byte past the cap", spool: strings.Repeat("x", maxBytes-recordBytes) + "\n", wantErr: errFull},
		{name: "a record that only the end of a cut-off line takes past the cap", spool: strings.Repeat("x", maxBytes-recordBytes), wantErr: errFull},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stateDir := t.TempDir()
			path := filepath.Join(stateDir, "policy-decisions", session+".jsonl")
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
			require.NoError(t, os.WriteFile(path, []byte(tc.spool), 0o600))

			err := Append(stateDir, session, []Record{record("a")})

			written, readErr := os.ReadFile(path)
			require.NoError(t, readErr)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				assert.Equal(t, tc.spool, string(written), "nothing is written")
				return
			}
			require.NoError(t, err)
			assert.Len(t, written, maxBytes)
		})
	}
}

func TestClaim_WithoutASpool(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()

	claimed := claim(t, stateDir)

	assert.Empty(t, claimed.Records)
	require.NoError(t, claimed.Release())
	assert.False(t, Pending(stateDir, session))
}

func TestClaim_ReleaseRemovesOnlyTheClaimedRecords(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	require.NoError(t, Append(stateDir, session, []Record{record("a")}))

	claimed := claim(t, stateDir)
	require.NoError(t, Append(stateDir, session, []Record{record("b")}))
	require.NoError(t, claimed.Release())

	assert.Equal(t, []string{"a"}, eventIDs(claimed.Records))
	assert.True(t, Pending(stateDir, session))
	next := claim(t, stateDir)
	assert.Equal(t, []string{"b"}, eventIDs(next.Records), "a record appended during the upload waits for the next one")
	require.NoError(t, next.Release())
	assert.False(t, Pending(stateDir, session))
}

func claimedAt(t *testing.T, stateDir string, now time.Time) Claimed {
	t.Helper()
	claimed, err := claimAt(stateDir, session, now)
	require.NoError(t, err)
	return claimed
}

func TestClaim_KeepsRecordsThatWereNotReleased(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	start := time.Now()
	require.NoError(t, Append(stateDir, session, []Record{record("a")}))

	failed := claimedAt(t, stateDir, start)
	require.NoError(t, Append(stateDir, session, []Record{record("b")}))

	assert.Equal(t, []string{"a"}, eventIDs(failed.Records))
	assert.True(t, Pending(stateDir, session))
	assert.Equal(t, []string{"b"}, eventIDs(claimedAt(t, stateDir, start.Add(time.Minute)).Records),
		"a claim that a sync may still be uploading stays with it")
	assert.Equal(t, []string{"a"}, eventIDs(claimedAt(t, stateDir, start.Add(staleClaimAge)).Records),
		"the claim of a sync that did not release it is retried")
}

func TestClaim_TakesOverOnlyStaleClaims(t *testing.T) {
	t.Parallel()
	now := time.Now()

	tests := []struct {
		name        string
		claim       string
		wantAdopted bool
	}{
		{name: "made now", claim: fmt.Sprint(now.UnixNano(), "-x"), wantAdopted: false},
		{name: "just younger than the age", claim: fmt.Sprint(now.Add(-staleClaimAge+time.Nanosecond).UnixNano(), "-x"), wantAdopted: false},
		{name: "as old as the age", claim: fmt.Sprint(now.Add(-staleClaimAge).UnixNano(), "-x"), wantAdopted: true},
		{name: "a day old", claim: fmt.Sprint(now.Add(-24*time.Hour).UnixNano(), "-x"), wantAdopted: true},
		{name: "made by a sync that started after this one", claim: fmt.Sprint(now.Add(time.Second).UnixNano(), "-x"), wantAdopted: false},
		{name: "dated just under an age after now", claim: fmt.Sprint(now.Add(staleClaimAge-time.Nanosecond).UnixNano(), "-x"), wantAdopted: false},
		{name: "dated a whole age after now", claim: fmt.Sprint(now.Add(staleClaimAge).UnixNano(), "-x"), wantAdopted: true},
		{name: "a fresh time without a random part", claim: fmt.Sprint(now.UnixNano()), wantAdopted: false},
		{name: "a stale time without a random part", claim: fmt.Sprint(now.Add(-staleClaimAge).UnixNano()), wantAdopted: true},
		{name: "a name without a time", claim: "unknown", wantAdopted: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stateDir := t.TempDir()
			folder := filepath.Join(stateDir, "policy-decisions")
			require.NoError(t, os.MkdirAll(folder, 0o700))
			line, err := json.Marshal(record("a"))
			require.NoError(t, err)
			path := filepath.Join(folder, session+"."+tc.claim+".claimed")
			require.NoError(t, os.WriteFile(path, append(line, '\n'), 0o600))

			claimed := claimedAt(t, stateDir, now)

			if !tc.wantAdopted {
				assert.Empty(t, claimed.Records)
				assert.FileExists(t, path)
				return
			}
			assert.Equal(t, []string{"a"}, eventIDs(claimed.Records))
			assert.NoFileExists(t, path)
			require.NoError(t, claimed.Release())
			assert.False(t, Pending(stateDir, session))
		})
	}
}

func TestClaim_GivesAStaleClaimToOneSync(t *testing.T) {
	t.Parallel()
	const syncs = 8
	stateDir := t.TempDir()
	start := time.Now()
	require.NoError(t, Append(stateDir, session, []Record{record("a")}))
	claimedAt(t, stateDir, start)

	var mu gosync.Mutex
	var got []string
	var errs []error
	var wg gosync.WaitGroup
	for range syncs {
		wg.Go(func() {
			claimed, err := claimAt(stateDir, session, start.Add(staleClaimAge))
			mu.Lock()
			got = append(got, eventIDs(claimed.Records)...)
			errs = append(errs, err)
			mu.Unlock()
		})
	}
	wg.Wait()

	require.NoError(t, errors.Join(errs...))
	assert.Equal(t, []string{"a"}, got)
}

func TestClaim_OverlappingSyncsKeepFailedUploadsOnce(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	start := time.Now()
	require.NoError(t, Append(stateDir, session, []Record{record("a")}))

	first := claimedAt(t, stateDir, start)
	require.NoError(t, Append(stateDir, session, []Record{record("b")}))
	second := claimedAt(t, stateDir, start.Add(time.Second))
	// Both uploads fail, so each sync writes its records back to the spool
	// for the next one, as glab minder audit sync does.
	for _, failed := range []Claimed{first, second} {
		require.NoError(t, Append(stateDir, session, failed.Records))
		require.NoError(t, failed.Release())
	}

	assert.Equal(t, []string{"a"}, eventIDs(first.Records))
	assert.Equal(t, []string{"b"}, eventIDs(second.Records))
	assert.Equal(t, []string{"a", "b"}, eventIDs(claimedAt(t, stateDir, start.Add(2*time.Second)).Records))
}

func TestClaim_StopsClaimingWhileTheClaimedSpoolsAreFull(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	folder := filepath.Join(stateDir, "policy-decisions")
	require.NoError(t, os.MkdirAll(folder, 0o700))
	now := time.Now()
	full := filepath.Join(folder, session+"."+fmt.Sprint(now.UnixNano(), "-1")+".claimed")
	require.NoError(t, os.WriteFile(full, []byte(strings.Repeat("x", maxBytes)+"\n"), 0o600))
	require.NoError(t, Append(stateDir, session, []Record{record("a")}))

	claimed := claimedAt(t, stateDir, now)

	assert.Empty(t, claimed.Records)
	assert.FileExists(t, full)
	assert.FileExists(t, filepath.Join(folder, session+".jsonl"))
}

func TestClaim_SkipsLinesItCannotRead(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	require.NoError(t, Append(stateDir, session, []Record{record("a")}))
	path := filepath.Join(stateDir, "policy-decisions", session+".jsonl")
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	require.NoError(t, err)
	_, err = f.WriteString("not json\n")
	require.NoError(t, err)
	require.NoError(t, f.Close())
	require.NoError(t, Append(stateDir, session, []Record{record("b")}))
	f, err = os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	require.NoError(t, err)
	_, err = f.WriteString(`{"event_id":"cut off`)
	require.NoError(t, err)
	require.NoError(t, f.Close())

	claimed := claim(t, stateDir)
	require.NoError(t, claimed.Release())

	assert.Equal(t, []string{"a", "b"}, eventIDs(claimed.Records))
	assert.False(t, Pending(stateDir, session), "a line that cannot be read must not stop later uploads")
}

func TestClaim_LosesNoRecordAppendedWhileSyncing(t *testing.T) {
	t.Parallel()
	// Claude Code runs the hooks of parallel tool calls at once.
	const parallel, calls = 8, 25

	tests := []struct {
		name  string
		syncs int
	}{
		{name: "one sync", syncs: 1},
		{name: "the Stop hook and the periodic sync at once", syncs: 2},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stateDir := t.TempDir()
			var mu gosync.Mutex
			uploaded := map[string]struct{}{}
			upload := func() {
				claimed, err := Claim(stateDir, session)
				// Windows refuses to rename the spool while a hook has it open,
				// which leaves the records for the next claim.
				if err != nil && runtime.GOOS != "windows" {
					t.Errorf("could not claim the spool: %v", err)
				}
				mu.Lock()
				for _, id := range eventIDs(claimed.Records) {
					uploaded[id] = struct{}{}
				}
				mu.Unlock()
				assert.NoError(t, claimed.Release())
			}

			var hooks gosync.WaitGroup
			for worker := range parallel {
				hooks.Go(func() {
					for call := range calls {
						assert.NoError(t, Append(stateDir, session, []Record{record(fmt.Sprint(worker, "-", call))}))
					}
				})
			}
			done := make(chan struct{})
			var syncs gosync.WaitGroup
			for range tc.syncs {
				syncs.Go(func() {
					for {
						select {
						case <-done:
							return
						default:
							upload()
							time.Sleep(time.Millisecond)
						}
					}
				})
			}
			hooks.Wait()
			close(done)
			syncs.Wait()
			upload()

			assert.Len(t, uploaded, parallel*calls)
			assert.False(t, Pending(stateDir, session))
		})
	}
}

func TestAppend_EndsALineThatAWriteCutOff(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	require.NoError(t, Append(stateDir, session, []Record{record("a")}))
	path := filepath.Join(stateDir, "policy-decisions", session+".jsonl")
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	require.NoError(t, err)
	_, err = f.WriteString(`{"event_id":"cut off`)
	require.NoError(t, err)
	require.NoError(t, f.Close())

	require.NoError(t, Append(stateDir, session, []Record{record("b")}))

	assert.Equal(t, []string{"a", "b"}, eventIDs(claim(t, stateDir).Records))
}

func TestAppend_WritesToANewSpoolWhenASyncClaimsAFullOne(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("Windows refuses to rename an open file")
	}
	stateDir := t.TempDir()
	path := filepath.Join(stateDir, "policy-decisions", session+".jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte(strings.Repeat("x", maxBytes-1)+"\n"), 0o600))
	full, err := os.OpenFile(path, os.O_RDWR|os.O_APPEND, 0o600)
	require.NoError(t, err)
	t.Cleanup(func() { full.Close() })
	require.NoError(t, os.Rename(path, filepath.Join(filepath.Dir(path), session+".1-1.claimed")))

	claimed, err := appendToFile(full, path, []byte("{}\n"))

	require.NoError(t, err, "a full spool that a sync claimed is not full any more")
	assert.True(t, claimed, "the records go to the new spool")
	info, err := full.Stat()
	require.NoError(t, err)
	assert.Equal(t, int64(maxBytes), info.Size(), "nothing is written to the claimed spool")
	require.NoError(t, Append(stateDir, session, []Record{record("a")}))
	assert.FileExists(t, path)
}

func TestRemove_DeletesTheSpoolsOfOneSession(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	const other = "other-session"
	require.NoError(t, Append(stateDir, session, []Record{record("a")}))
	claim(t, stateDir)
	require.NoError(t, Append(stateDir, session, []Record{record("b")}))
	require.NoError(t, Append(stateDir, other, []Record{record("c")}))

	require.NoError(t, Remove(stateDir, session))

	assert.False(t, Pending(stateDir, session))
	assert.True(t, Pending(stateDir, other))
	require.NoError(t, Remove(stateDir, session), "removing nothing is not an error")
}

func TestRemoveStale(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	old := time.Now().Add(-48 * time.Hour)
	for _, sessionID := range []string{"old", "old-kept", "recent"} {
		require.NoError(t, Append(stateDir, sessionID, []Record{record("a")}))
	}
	claimed, err := Claim(stateDir, "old")
	require.NoError(t, err)
	require.NotEmpty(t, claimed.Records)
	require.NoError(t, Append(stateDir, "old", []Record{record("b")}))
	entries, err := os.ReadDir(filepath.Join(stateDir, "policy-decisions"))
	require.NoError(t, err)
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), "recent") {
			require.NoError(t, os.Chtimes(filepath.Join(stateDir, "policy-decisions", entry.Name()), old, old))
		}
	}

	require.NoError(t, RemoveStale(stateDir, time.Now().Add(-24*time.Hour), func(sessionID string) bool { return sessionID == "old-kept" }))

	assert.False(t, Pending(stateDir, "old"), "the spool and the claimed spool are removed")
	assert.True(t, Pending(stateDir, "old-kept"))
	assert.True(t, Pending(stateDir, "recent"))
}

func TestRemoveStale_WithoutSpools(t *testing.T) {
	t.Parallel()

	require.NoError(t, RemoveStale(t.TempDir(), time.Now(), func(string) bool { return false }))
}
