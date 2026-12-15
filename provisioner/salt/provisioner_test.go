// Copyright (c) HashiCorp, Inc.
// SPDX-License-Identifier: MPL-2.0

package salt

import (
	"archive/zip"
	"bytes"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	packersdk "github.com/hashicorp/packer-plugin-sdk/packer"
)

// writeTree creates the given files (relative path -> contents) below a new
// temporary directory and returns that directory.
func writeTree(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for rel, contents := range files {
		path := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func readZip(t *testing.T, data []byte) map[string]string {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatalf("not a valid zip archive: %s", err)
	}
	files := map[string]string{}
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			t.Fatal(err)
		}
		files[f.Name] = string(b)
	}
	return files
}

func TestZipDirIncludesNestedFilesWithSlashPaths(t *testing.T) {
	want := map[string]string{
		"top.sls":                "base: {}",
		"hardening/init.sls":     "include: []",
		"hardening/crypto.sls":   "crypto",
		"hardening/a/b/deep.sls": "deep",
	}
	src := writeTree(t, want)

	var buf bytes.Buffer
	count, err := zipDir(src, &buf)
	if err != nil {
		t.Fatal(err)
	}
	if count != len(want) {
		t.Errorf("count = %d, want %d", count, len(want))
	}

	got := readZip(t, buf.Bytes())
	var names []string
	for name := range got {
		names = append(names, name)
	}
	sort.Strings(names)
	if len(got) != len(want) {
		t.Fatalf("archive contains %v, want %d files", names, len(want))
	}
	for name, contents := range want {
		if got[name] != contents {
			t.Errorf("archive entry %q = %q, want %q (entries: %v)", name, got[name], contents, names)
		}
	}
}

func TestUploadDirWindowsUploadsSingleArchiveAndExpandsIt(t *testing.T) {
	src := writeTree(t, map[string]string{
		"top.sls":              "base: {}",
		"hardening/crypto.sls": "crypto",
	})
	p := &Provisioner{config: Config{TargetOS: "windows"}}
	comm := &packersdk.MockCommunicator{}
	ui := packersdk.TestUi(t)

	dst := "C:/Windows/Temp/packer-provisioner-salt"
	if err := p.uploadDir(ui, comm, dst, src); err != nil {
		t.Fatal(err)
	}

	if comm.UploadDirDst != "" {
		t.Errorf("UploadDir should not be used on Windows, got dst %q", comm.UploadDirDst)
	}
	if comm.UploadPath != dst+".zip" {
		t.Errorf("UploadPath = %q, want %q", comm.UploadPath, dst+".zip")
	}
	if got := readZip(t, []byte(comm.UploadData)); got["hardening/crypto.sls"] != "crypto" || got["top.sls"] != "base: {}" {
		t.Errorf("uploaded archive has unexpected contents: %v", got)
	}

	cmd := comm.StartCmd.Command
	for _, want := range []string{
		"Expand-Archive -LiteralPath '" + dst + ".zip' -DestinationPath '" + dst + "' -Force",
		"Remove-Item -LiteralPath '" + dst + ".zip' -Force",
		"$ErrorActionPreference = 'Stop'",
	} {
		if !strings.Contains(cmd, want) {
			t.Errorf("extract command %q does not contain %q", cmd, want)
		}
	}
}

func TestUploadDirWindowsFailsWhenExtractFails(t *testing.T) {
	src := writeTree(t, map[string]string{"top.sls": "base: {}"})
	p := &Provisioner{config: Config{TargetOS: "windows"}}
	comm := &packersdk.MockCommunicator{StartExitStatus: 1}

	if err := p.uploadDir(packersdk.TestUi(t), comm, "C:/Windows/Temp/packer-provisioner-salt", src); err == nil {
		t.Fatal("expected an error when the archive cannot be expanded")
	}
}

func TestUploadDirLinuxStillUsesUploadDir(t *testing.T) {
	src := writeTree(t, map[string]string{"top.sls": "base: {}"})
	p := &Provisioner{config: Config{TargetOS: "linux"}}
	comm := &packersdk.MockCommunicator{}

	if err := p.uploadDir(packersdk.TestUi(t), comm, "/tmp/packer-provisioner-salt", src); err != nil {
		t.Fatal(err)
	}
	if comm.UploadDirDst != "/tmp/packer-provisioner-salt" || comm.UploadDirSrc != src+"/" {
		t.Errorf("UploadDir called with dst %q src %q", comm.UploadDirDst, comm.UploadDirSrc)
	}
	if comm.UploadCalled {
		t.Error("Upload (archive) should not be used on Linux")
	}
}

// PowerShell evaluates `-Command {...}` launched from cmd.exe as a script
// block literal and prints it instead of running it, so the Windows directory
// commands must pass a quoted string instead.
func TestWindowsDirectoryCommandsAreNotScriptBlocks(t *testing.T) {
	for _, key := range []string{"cmdCreateDir_windows", "cmdDeleteDir_windows", "cmdExtractArchive_windows"} {
		cmd := saltCommandMap[key]
		if strings.Contains(cmd, "-Command {") {
			t.Errorf("%s uses a script block: %s", key, cmd)
		}
		if !strings.Contains(cmd, "-Command \"") {
			t.Errorf("%s does not pass a quoted command string: %s", key, cmd)
		}
	}
}
