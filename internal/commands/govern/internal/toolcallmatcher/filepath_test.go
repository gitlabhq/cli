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
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, filePathForms(tt.filePath, tt.cwd, "/no-such-home/dev"))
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

	forms := filePathForms("~"+string(filepath.Separator)+".ssh", "", home)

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

		forms := filePathForms("innocent/token", dir, "")

		assert.Equal(t, []string{
			"innocent/token",
			filepath.ToSlash(filepath.Join(dir, "innocent", "token")),
			filepath.ToSlash(filepath.Join(realDir, "secrets", "token")),
		}, forms)
	})

	t.Run("a new file in a linked folder", func(t *testing.T) {
		t.Parallel()

		forms := filePathForms(filepath.Join(dir, "innocent", "new"), "", "")

		assert.Contains(t, forms, filepath.ToSlash(filepath.Join(realDir, "secrets", "new")))
	})

	t.Run("a new file in folders that do not exist yet under a linked folder", func(t *testing.T) {
		t.Parallel()

		forms := filePathForms(filepath.Join(dir, "innocent", "a", "b", "new"), "", "")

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

			forms := filePathForms("link/../../.ssh/"+name, cwd, "")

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

	forms := filePathForms("dirlink/../evil", filepath.Join(dir, "repo"), "")

	assert.Contains(t, forms, filepath.ToSlash(filepath.Join(realDir, "secret", "key")))
	assert.Contains(t, forms, filepath.ToSlash(filepath.Join(realDir, "elsewhere", "evil")))
}

func TestFilePathForms_PutsAPathRootedWithoutADriveOnTheWorkingDirectorysDrive(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "windows" {
		t.Skip("only Windows has paths that are rooted but not absolute")
	}

	for _, filePath := range []string{`\Users\dev\.ssh\id_rsa`, "/Users/dev/.ssh/id_rsa"} {
		forms := filePathForms(filePath, `C:\repo`, "")

		assert.Contains(t, forms, "C:/Users/dev/.ssh/id_rsa", filePath)
		assert.NotContains(t, forms, "C:/repo/Users/dev/.ssh/id_rsa", filePath)
	}
}

func TestFilePathForms_PutsAPathRelativeToADriveUnderThatDrivesWorkingDirectory(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "windows" {
		t.Skip("only Windows has paths relative to a drive's working directory")
	}

	assert.Contains(t, filePathForms(`c:.ssh\id_rsa`, `C:\Users\dev`, ""), "C:/Users/dev/.ssh/id_rsa")
	otherDrive, err := filepath.Abs(`D:.ssh\id_rsa`)
	require.NoError(t, err)
	forms := filePathForms(`D:.ssh\id_rsa`, `C:\Users\dev`, "")
	assert.Contains(t, forms, filepath.ToSlash(otherDrive))
	assert.NotContains(t, forms, "C:/Users/dev/D:.ssh/id_rsa")
}

func TestFilePathForms_LeavesAnEmptyPathAlone(t *testing.T) {
	t.Parallel()

	assert.Equal(t, []string{""}, filePathForms("", "/repo", "/Users/dev"))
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

			assert.Contains(t, filePathForms(tt.filePath, dir, ""), tt.want)
		})
	}
	t.Run("a link to itself", func(t *testing.T) {
		t.Parallel()

		forms := filePathForms("loop", dir, "")

		assert.Equal(t, []string{"loop", filepath.ToSlash(filepath.Join(dir, "loop"))}, forms)
	})
}

func TestFilePathForms_KeepsTheCaseAsTyped(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".env"), []byte("x"), 0o600))
	realDir, err := filepath.EvalSymlinks(dir)
	require.NoError(t, err)

	forms := filePathForms(".ENV", realDir, "")

	assert.Equal(t, []string{".ENV", filepath.ToSlash(filepath.Join(realDir, ".ENV"))}, forms)
}
