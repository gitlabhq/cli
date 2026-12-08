//go:build !integration

package toolcallmatcher

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFilePathForms(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("the cases use Unix absolute paths")
	}

	tests := []struct {
		name     string
		filePath string
		cwd      string
		foldCase bool
		want     []string
	}{
		{
			name:     "an absolute path",
			filePath: "/no-such-repo/.env",
			cwd:      "/work/app",
			want:     []string{"/no-such-repo/.env"},
		},
		{
			name:     "an absolute path that is not clean",
			filePath: "/no-such-repo/sub/../.env",
			cwd:      "/work/app",
			want:     []string{"/no-such-repo/sub/../.env", "/no-such-repo/.env"},
		},
		{
			name:     "a relative path",
			filePath: ".env",
			cwd:      "/no-such-work/app",
			want:     []string{".env", "/no-such-work/app/.env"},
		},
		{
			name:     "a relative path that climbs out of the folder",
			filePath: "../secrets/token",
			cwd:      "/no-such-work/app",
			want:     []string{"../secrets/token", "/no-such-work/secrets/token"},
		},
		{
			name:     "a path in the home folder",
			filePath: "~/.ssh/id_rsa",
			cwd:      "/no-such-work/app",
			want:     []string{"~/.ssh/id_rsa", "/no-such-home/dev/.ssh/id_rsa"},
		},
		{
			name:     "a path in another user's home folder is not expanded",
			filePath: "~root/.ssh/id_rsa",
			cwd:      "/no-such-work/app",
			want:     []string{"~root/.ssh/id_rsa", "/no-such-work/app/~root/.ssh/id_rsa"},
		},
		{
			name:     "a relative path without a folder to resolve it from",
			filePath: "./.env",
			cwd:      "",
			want:     []string{"./.env", ".env"},
		},
		{
			name:     "lower-case forms on a file system that ignores case",
			filePath: "Config/.ENV",
			cwd:      "/No-Such-Repo",
			foldCase: true,
			want:     []string{"Config/.ENV", "/No-Such-Repo/Config/.ENV", "config/.env", "/no-such-repo/config/.env"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, filePathForms(tt.filePath, tt.cwd, "/no-such-home/dev", tt.foldCase))
		})
	}
}

func TestFilePathForms_ExpandsTheUsersHomeFolder(t *testing.T) {
	t.Parallel()
	home, err := os.UserHomeDir()
	require.NoError(t, err)

	assert.Contains(t, FilePathForms("~/.ssh/id_rsa", t.TempDir()), filepath.ToSlash(filepath.Join(home, ".ssh", "id_rsa")))
}

func TestFilePathForms_ExpandsTheHomeFolderBeforeTheSeparator(t *testing.T) {
	t.Parallel()
	home := t.TempDir()

	forms := filePathForms("~"+string(filepath.Separator)+".ssh", "", home, false)

	assert.Contains(t, forms, filepath.ToSlash(filepath.Join(home, ".ssh")))
}

func TestFilePathForms_ResolvesSymbolicLinks(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("creating a symbolic link needs a privilege on Windows")
	}
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "secrets"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "secrets", "token"), []byte("x"), 0o600))
	require.NoError(t, os.Symlink(filepath.Join(dir, "secrets"), filepath.Join(dir, "innocent")))
	realDir, err := filepath.EvalSymlinks(dir)
	require.NoError(t, err)

	t.Run("an existing file through a linked folder", func(t *testing.T) {
		t.Parallel()

		forms := filePathForms("innocent/token", dir, "", false)

		assert.Equal(t, []string{
			"innocent/token",
			filepath.ToSlash(filepath.Join(dir, "innocent", "token")),
			filepath.ToSlash(filepath.Join(realDir, "secrets", "token")),
		}, forms)
	})

	t.Run("a new file in a linked folder", func(t *testing.T) {
		t.Parallel()

		forms := filePathForms(filepath.Join(dir, "innocent", "new"), "", "", false)

		assert.Contains(t, forms, filepath.ToSlash(filepath.Join(realDir, "secrets", "new")))
	})

	t.Run("a new file in folders that do not exist yet under a linked folder", func(t *testing.T) {
		t.Parallel()

		forms := filePathForms(filepath.Join(dir, "innocent", "a", "b", "new"), "", "", false)

		assert.Contains(t, forms, filepath.ToSlash(filepath.Join(realDir, "secrets", "a", "b", "new")))
	})
}

func TestFilePathForms_ClimbsFromALinkTarget(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("creating a symbolic link needs a privilege on Windows")
	}
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "home", "proj", "sub"), 0o700))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "home", ".ssh"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "home", ".ssh", "id_rsa"), []byte("x"), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "repo"), 0o700))
	require.NoError(t, os.Symlink(filepath.Join(dir, "home", "proj", "sub"), filepath.Join(dir, "repo", "link")))
	realDir, err := filepath.EvalSymlinks(dir)
	require.NoError(t, err)
	cwd := filepath.Join(dir, "repo")

	for _, name := range []string{"id_rsa", "new"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			forms := filePathForms("link/../../.ssh/"+name, cwd, "", false)

			assert.Contains(t, forms, filepath.ToSlash(filepath.Join(dir, ".ssh", name)))
			assert.Contains(t, forms, filepath.ToSlash(filepath.Join(realDir, "home", ".ssh", name)))
		})
	}
}

func TestFilePathForms_ResolvesThePathAToolCleansBeforeOpeningIt(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("creating a symbolic link needs a privilege on Windows")
	}
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "secret"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "secret", "key"), []byte("x"), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "elsewhere", "a"), 0o700))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "repo"), 0o700))
	require.NoError(t, os.Symlink(filepath.Join(dir, "secret", "key"), filepath.Join(dir, "repo", "evil")))
	require.NoError(t, os.Symlink(filepath.Join(dir, "elsewhere", "a"), filepath.Join(dir, "repo", "dirlink")))
	realDir, err := filepath.EvalSymlinks(dir)
	require.NoError(t, err)

	forms := filePathForms("dirlink/../evil", filepath.Join(dir, "repo"), "", false)

	assert.Contains(t, forms, filepath.ToSlash(filepath.Join(realDir, "secret", "key")))
	assert.Contains(t, forms, filepath.ToSlash(filepath.Join(realDir, "elsewhere", "evil")))
}

func TestFilePathForms_PutsAPathRootedWithoutADriveOnTheWorkingDirectorysDrive(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "windows" {
		t.Skip("only Windows has paths that are rooted but not absolute")
	}

	for _, filePath := range []string{`\Users\dev\.ssh\id_rsa`, "/Users/dev/.ssh/id_rsa"} {
		forms := filePathForms(filePath, `C:\repo`, "", false)

		assert.Contains(t, forms, "C:/Users/dev/.ssh/id_rsa", filePath)
		assert.NotContains(t, forms, "C:/repo/Users/dev/.ssh/id_rsa", filePath)
	}
}

func TestFilePathForms_PutsAPathRelativeToADriveUnderThatDrivesWorkingDirectory(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "windows" {
		t.Skip("only Windows has paths relative to a drive's working directory")
	}

	assert.Contains(t, filePathForms(`c:.ssh\id_rsa`, `C:\Users\dev`, "", false), "C:/Users/dev/.ssh/id_rsa")
	otherDrive, err := filepath.Abs(`D:.ssh\id_rsa`)
	require.NoError(t, err)
	forms := filePathForms(`D:.ssh\id_rsa`, `C:\Users\dev`, "", false)
	assert.Contains(t, forms, filepath.ToSlash(otherDrive))
	assert.NotContains(t, forms, "C:/Users/dev/D:.ssh/id_rsa")
}

func TestFilePathForms_LeavesAnEmptyPathAlone(t *testing.T) {
	t.Parallel()

	assert.Equal(t, []string{""}, filePathForms("", "/repo", "/Users/dev", true))
}

func TestFilePathForms_ResolvesADanglingLink(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("creating a symbolic link needs a privilege on Windows")
	}
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "home", ".ssh"), 0o700))
	realDir, err := filepath.EvalSymlinks(dir)
	require.NoError(t, err)
	keys := filepath.ToSlash(filepath.Join(realDir, "home", ".ssh", "authorized_keys"))
	links := map[string]string{
		"absolute": filepath.Join(dir, "home", ".ssh", "authorized_keys"),
		"relative": filepath.Join("home", ".ssh", "authorized_keys"),
		"chained":  "absolute",
		"folder":   filepath.Join("home", ".ssh", "new", "deeper"),
		"loop":     "loop",
	}
	const chainLength = maxDanglingLinks - 1
	for i := range chainLength - 1 {
		links[fmt.Sprintf("chain%d", i)] = fmt.Sprintf("chain%d", i+1)
	}
	links[fmt.Sprintf("chain%d", chainLength-1)] = "absolute"
	for name, target := range links {
		require.NoError(t, os.Symlink(target, filepath.Join(dir, name)))
	}

	tests := []struct {
		filePath string
		want     string
	}{
		{filePath: "absolute", want: keys},
		{filePath: "relative", want: keys},
		{filePath: "chained", want: keys},
		{filePath: "chain0", want: keys},
		{filePath: "folder/authorized_keys", want: filepath.ToSlash(filepath.Join(realDir, "home", ".ssh", "new", "deeper", "authorized_keys"))},
	}
	for _, tt := range tests {
		t.Run(tt.filePath, func(t *testing.T) {
			t.Parallel()

			assert.Contains(t, filePathForms(tt.filePath, dir, "", false), tt.want)
		})
	}
	t.Run("a link to itself", func(t *testing.T) {
		t.Parallel()

		forms := filePathForms("loop", dir, "", false)

		assert.Equal(t, []string{"loop", filepath.ToSlash(filepath.Join(dir, "loop"))}, forms)
	})
}

func TestFilePathForms_AddsEachElementInItsCaseOnDisk(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "Home", ".ssh"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "Home", ".ssh", "id_rsa"), []byte("x"), 0o600))
	if _, err := os.Stat(filepath.Join(dir, "HOME", ".SSH")); err != nil {
		t.Skip("the file system of the temporary folder is case-sensitive")
	}
	realDir, err := filepath.EvalSymlinks(dir)
	require.NoError(t, err)

	tests := []struct {
		filePath string
		want     string
	}{
		{filePath: "HOME/.SSH/ID_RSA", want: filepath.Join(realDir, "Home", ".ssh", "id_rsa")},
		{filePath: "home/.SSH/New/Key", want: filepath.Join(realDir, "Home", ".ssh", "New", "Key")},
	}
	for _, tt := range tests {
		t.Run(tt.filePath, func(t *testing.T) {
			t.Parallel()

			forms := filePathForms(tt.filePath, dir, "", true)

			assert.Contains(t, forms, filepath.ToSlash(tt.want))
		})
	}
	t.Run("a trusted folder keeps its case", func(t *testing.T) {
		t.Parallel()
		home := filepath.Join(realDir, "HOME")

		onDisk := caseOnDisk(filepath.Join(home, ".SSH", "ID_RSA"), "", home)

		assert.Equal(t, filepath.Join(home, ".ssh", "id_rsa"), onDisk)
	})
	t.Run("a trusted folder typed in another case takes its trusted case", func(t *testing.T) {
		t.Parallel()
		home := filepath.Join(realDir, "HOME")

		onDisk := caseOnDisk(filepath.Join(realDir, "home", ".SSH", "ID_RSA"), "", home)

		assert.Equal(t, filepath.Join(home, ".ssh", "id_rsa"), onDisk)
	})
}

func TestFilePathForms_AddsTheCaseOnDiskOfANameTypedThroughALink(t *testing.T) {
	t.Parallel()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	home := filepath.Join(dir, "home")
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "dotfiles", "ssh"), 0o700))
	require.NoError(t, os.MkdirAll(home, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "dotfiles", "ssh", "config"), []byte("x"), 0o600))
	if err := os.Symlink(filepath.Join(dir, "dotfiles", "ssh"), filepath.Join(home, ".ssh")); err != nil {
		t.Skipf("cannot create a symbolic link: %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, ".SSH", "CONFIG")); err != nil {
		t.Skip("the file system of the temporary folder is case-sensitive")
	}

	forms := filePathForms("~/.SSH/config", dir, home, true)

	assert.Contains(t, forms, filepath.ToSlash(filepath.Join(home, ".ssh", "config")), "a rule on the link's own path still matches")
}

func TestNameInFolder(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dir, "Home"), 0o700))

	t.Run("takes the case the folder lists", func(t *testing.T) {
		t.Parallel()
		name, ok := nameInFolder(dir, "HOME", maxListedNames)

		assert.True(t, ok)
		assert.Equal(t, "Home", name)
	})
	t.Run("reports a name the folder does not list", func(t *testing.T) {
		t.Parallel()
		_, ok := nameInFolder(dir, "work", maxListedNames)

		assert.False(t, ok)
	})
	t.Run("reports a folder it cannot open", func(t *testing.T) {
		t.Parallel()
		_, ok := nameInFolder(filepath.Join(dir, "missing"), "Home", maxListedNames)

		assert.False(t, ok)
	})
}

func TestNameInFolder_PrefersTheExactName(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "Config"), []byte("x"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config"), []byte("y"), 0o600))
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	if len(entries) != 2 {
		t.Skip("the file system of the temporary folder ignores case")
	}

	name, ok := nameInFolder(dir, "config", maxListedNames)

	assert.True(t, ok)
	assert.Equal(t, "config", name, "the exact name wins over one that differs in case")
}

func TestNameInFolder_ReadsAtMostTheLimit(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a"), nil, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "b"), nil, 0o600))

	_, foundA := nameInFolder(dir, "a", 1)
	_, foundB := nameInFolder(dir, "b", 1)

	assert.NotEqual(t, foundA, foundB, "one name is read, whichever the folder lists first")
	_, ok := nameInFolder(dir, "a", 0)
	assert.False(t, ok)
}

func TestFilePathForms_KeepsTheCaseOnACaseSensitivePlatform(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".env"), []byte("x"), 0o600))
	realDir, err := filepath.EvalSymlinks(dir)
	require.NoError(t, err)

	forms := filePathForms(".ENV", realDir, "", false)

	assert.Equal(t, []string{".ENV", filepath.ToSlash(filepath.Join(realDir, ".ENV"))}, forms)
}

func TestCaseOnDisk_KeepsAnExactNameOnACaseSensitiveFileSystem(t *testing.T) {
	t.Parallel()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".env"), []byte("x"), 0o600))
	if err := os.WriteFile(filepath.Join(dir, ".ENV"), []byte("y"), 0o600); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	if len(entries) != 2 {
		t.Skip("the file system of the temporary folder ignores case")
	}

	assert.Equal(t, filepath.Join(dir, ".ENV"), caseOnDisk(filepath.Join(dir, ".ENV")))
}
