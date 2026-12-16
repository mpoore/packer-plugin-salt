// Copyright (c) HashiCorp, Inc.
// SPDX-License-Identifier: MPL-2.0

package salt

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	packersdk "github.com/hashicorp/packer-plugin-sdk/packer"
)

// probeResponse scripts how fakeComm answers one command.
type probeResponse struct {
	stdout string
	stderr string
	exit   int
	hang   bool // never exit, to exercise the probe timeout
}

// fakeComm answers each command by the first entry whose key is a substring
// of it, and records every command run. Unmatched commands exit 0 silently.
type fakeComm struct {
	mu        sync.Mutex
	responses map[string]probeResponse
	commands  []string
}

func (c *fakeComm) Start(ctx context.Context, cmd *packersdk.RemoteCmd) error {
	c.mu.Lock()
	c.commands = append(c.commands, cmd.Command)
	c.mu.Unlock()

	var resp probeResponse
	for key, r := range c.responses {
		if strings.Contains(cmd.Command, key) {
			resp = r
			break
		}
	}
	go func() {
		if resp.hang {
			<-ctx.Done()
			return
		}
		if cmd.Stdout != nil {
			_, _ = io.WriteString(cmd.Stdout, resp.stdout)
		}
		if cmd.Stderr != nil {
			_, _ = io.WriteString(cmd.Stderr, resp.stderr)
		}
		cmd.SetExited(resp.exit)
	}()
	return nil
}

func (c *fakeComm) Upload(string, io.Reader, *os.FileInfo) error { return nil }
func (c *fakeComm) UploadDir(string, string, []string) error     { return nil }
func (c *fakeComm) Download(string, io.Writer) error             { return nil }
func (c *fakeComm) DownloadDir(string, string, []string) error   { return nil }
func (c *fakeComm) ran(substr string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, cmd := range c.commands {
		if strings.Contains(cmd, substr) {
			return true
		}
	}
	return false
}

func windowsGuest() map[string]probeResponse {
	return map[string]probeResponse{
		"powershell": {stdout: "Win32NT\r\n"},
		"uname":      {stderr: "'uname' is not recognized as an internal or external command,", exit: 1},
	}
}

func linuxGuest() map[string]probeResponse {
	return map[string]probeResponse{
		"powershell": {stderr: "sh: powershell: command not found", exit: 127},
		"uname":      {stdout: "Linux\n"},
	}
}

// --- Fix 2: ConnType shortcut ----------------------------------------------

func TestDetectGuestOSWindowsConnTypesSkipProbes(t *testing.T) {
	for _, connType := range []string{"winrm", "dockerWindowsContainer"} {
		t.Run(connType, func(t *testing.T) {
			// Even a guest whose probes would all fail is detected as Windows.
			comm := &fakeComm{responses: map[string]probeResponse{
				"powershell": {hang: true}, "uname": {exit: 1},
			}}
			p := &Provisioner{generatedData: map[string]interface{}{"ConnType": connType}, probeTimeout: time.Second}

			got, err := p.detectGuestOS(comm, packersdk.TestUi(t))
			if err != nil {
				t.Fatal(err)
			}
			if got != "windows" {
				t.Errorf("got %q, want windows", got)
			}
			if len(comm.commands) != 0 {
				t.Errorf("expected no probes, ran %v", comm.commands)
			}
		})
	}
}

func TestDetectGuestOSSSHStillProbes(t *testing.T) {
	// Windows over OpenSSH must be detected by probing, not by ConnType.
	comm := &fakeComm{responses: windowsGuest()}
	p := &Provisioner{generatedData: map[string]interface{}{"ConnType": "ssh"}}

	got, err := p.detectGuestOS(comm, packersdk.TestUi(t))
	if err != nil {
		t.Fatal(err)
	}
	if got != "windows" || !comm.ran("powershell") {
		t.Errorf("got %q after commands %v, want windows via the PowerShell probe", got, comm.commands)
	}
}

func TestDetectGuestOSWithoutConnTypeProbes(t *testing.T) {
	for name, gd := range map[string]map[string]interface{}{
		"nil generated data": nil,
		"missing ConnType":   {},
		"non-string":         {"ConnType": 42},
	} {
		t.Run(name, func(t *testing.T) {
			comm := &fakeComm{responses: linuxGuest()}
			p := &Provisioner{generatedData: gd}
			got, err := p.detectGuestOS(comm, packersdk.TestUi(t))
			if err != nil {
				t.Fatal(err)
			}
			if got != "linux" {
				t.Errorf("got %q, want linux", got)
			}
		})
	}
}

// --- Fix 3: sturdier probe ---------------------------------------------------

func TestWindowsProbeSkipsProfileAndIsNonInteractive(t *testing.T) {
	for _, flag := range []string{"-NoProfile", "-NonInteractive"} {
		if !strings.Contains(probeWindowsCmd, flag) {
			t.Errorf("Windows probe %q does not pass %s", probeWindowsCmd, flag)
		}
	}
}

func TestDefaultProbeTimeoutAllowsSlowFirstPowerShellStart(t *testing.T) {
	// The 10s timeout in 0.7.1 failed Windows builds whose first PowerShell
	// launch was slow. Keep the default well above that.
	if defaultProbeTimeout < 30*time.Second {
		t.Errorf("defaultProbeTimeout = %s, want at least 30s", defaultProbeTimeout)
	}
}

func TestDetectGuestOSSlowProbeWithinTimeoutSucceeds(t *testing.T) {
	comm := &slowComm{fakeComm: fakeComm{responses: windowsGuest()}, delay: 50 * time.Millisecond}
	p := &Provisioner{probeTimeout: time.Second}

	got, err := p.detectGuestOS(comm, packersdk.TestUi(t))
	if err != nil {
		t.Fatal(err)
	}
	if got != "windows" {
		t.Errorf("got %q, want windows", got)
	}
}

// slowComm delays every command's start, like a guest under load.
type slowComm struct {
	fakeComm
	delay time.Duration
}

func (c *slowComm) Start(ctx context.Context, cmd *packersdk.RemoteCmd) error {
	time.Sleep(c.delay)
	return c.fakeComm.Start(ctx, cmd)
}

// --- Fix 4: diagnostic error -------------------------------------------------

func TestDetectGuestOSErrorExplainsEachProbe(t *testing.T) {
	// This reproduces the 0.7.1 failure: PowerShell too slow, uname absent.
	comm := &fakeComm{responses: map[string]probeResponse{
		"powershell": {hang: true},
		"uname":      {stderr: "'uname' is not recognized as an internal or external command,\r\noperable program or batch file.", exit: 1},
	}}
	p := &Provisioner{probeTimeout: 20 * time.Millisecond}

	_, err := p.detectGuestOS(comm, packersdk.TestUi(t))
	if err == nil {
		t.Fatal("expected an error")
	}
	msg := err.Error()
	for _, want := range []string{
		"set os_type explicitly",
		"Windows probe timed out after 20ms",
		"Linux probe exited with status 1: 'uname' is not recognized as an internal or external command,",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q does not contain %q", msg, want)
		}
	}
	if strings.Contains(msg, "operable program") {
		t.Errorf("error should only include the first stderr line: %q", msg)
	}
}

func TestDetectGuestOSErrorReportsUnexpectedOutput(t *testing.T) {
	comm := &fakeComm{responses: map[string]probeResponse{
		"powershell": {stdout: "Unix"},
		"uname":      {stdout: "Darwin"},
	}}
	p := &Provisioner{}

	_, err := p.detectGuestOS(comm, packersdk.TestUi(t))
	if err == nil {
		t.Fatal("expected an error")
	}
	for _, want := range []string{`Windows probe returned unexpected output "Unix"`, `Linux probe returned unexpected output "Darwin"`} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not contain %q", err.Error(), want)
		}
	}
}

// --- Fix 1: os_type overrides detection -----------------------------------

func prepareRaw(t *testing.T, extra map[string]interface{}) map[string]interface{} {
	t.Helper()
	dir := t.TempDir()
	state := filepath.Join(dir, "top.sls")
	if err := os.WriteFile(state, []byte("base: {}"), 0o644); err != nil {
		t.Fatal(err)
	}
	raw := map[string]interface{}{"state_files": []string{state}}
	for k, v := range extra {
		raw[k] = v
	}
	return raw
}

func TestPrepareOSType(t *testing.T) {
	cases := []struct {
		name        string
		value       interface{}
		wantOS      string
		wantUserSet bool
		wantErr     bool
	}{
		{"unset", nil, "linux", false, false},
		{"windows", "windows", "windows", true, false},
		{"mixed case", "Windows", "windows", true, false},
		{"linux", "linux", "linux", true, false},
		{"invalid", "solaris", "", true, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			extra := map[string]interface{}{}
			if tc.value != nil {
				extra["os_type"] = tc.value
			}
			p := &Provisioner{}
			err := p.Prepare(prepareRaw(t, extra))
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), "os_type") {
					t.Fatalf("expected a os_type error, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if p.config.OSType != tc.wantOS || p.userSetOSType != tc.wantUserSet {
				t.Errorf("OSType = %q, userSetOSType = %v; want %q, %v",
					p.config.OSType, p.userSetOSType, tc.wantOS, tc.wantUserSet)
			}
		})
	}
}

func TestProvisionWithOSTypeSkipsDetection(t *testing.T) {
	p := &Provisioner{}
	if err := p.Prepare(prepareRaw(t, map[string]interface{}{"os_type": "windows"})); err != nil {
		t.Fatal(err)
	}
	// Probes would fail if they ran, as in the 0.7.1 failure.
	comm := &fakeComm{responses: map[string]probeResponse{
		"powershell -NoProfile -NonInteractive -Command [System.Environment]": {hang: true},
		"uname": {exit: 1},
	}}
	p.probeTimeout = time.Second

	if err := p.Provision(context.Background(), packersdk.TestUi(t), comm, map[string]interface{}{}); err != nil {
		t.Fatal(err)
	}
	if comm.ran("OSVersion.Platform") || comm.ran("uname") {
		t.Errorf("detection probes ran despite os_type: %v", comm.commands)
	}
	if p.config.StateDir != saltConfigMap["configStateDir_windows"] {
		t.Errorf("StateDir = %q, want the Windows default", p.config.StateDir)
	}
}

func TestProvisionWithoutOSTypeDetects(t *testing.T) {
	p := &Provisioner{}
	if err := p.Prepare(prepareRaw(t, nil)); err != nil {
		t.Fatal(err)
	}
	comm := &fakeComm{responses: windowsGuest()}

	if err := p.Provision(context.Background(), packersdk.TestUi(t), comm, map[string]interface{}{"ConnType": "ssh"}); err != nil {
		t.Fatal(err)
	}
	if p.config.OSType != "windows" || p.config.StateDir != saltConfigMap["configStateDir_windows"] {
		t.Errorf("OSType = %q, StateDir = %q; want Windows detected and its defaults applied",
			p.config.OSType, p.config.StateDir)
	}
}

// --- 1.0.0: deprecated options removed --------------------------------------

func TestPrepareRejectsRemovedOptions(t *testing.T) {
	for key, value := range map[string]interface{}{
		"staging_directory": "/tmp/salt",
		"env_var_format":    "%s=%s ",
	} {
		t.Run(key, func(t *testing.T) {
			p := &Provisioner{}
			err := p.Prepare(prepareRaw(t, map[string]interface{}{key: value}))
			if err == nil || !strings.Contains(err.Error(), key) {
				t.Errorf("expected an error naming %q, got %v", key, err)
			}
		})
	}
}

func TestEnvVarsUseDetectedOSFormat(t *testing.T) {
	cases := map[string]string{
		"linux":   "A='1' B='two' ",
		"windows": `set "A=1" & set "B=two" & `,
	}
	for osType, want := range cases {
		t.Run(osType, func(t *testing.T) {
			p := &Provisioner{config: Config{OSType: osType, EnvVars: []string{"B=two", "A=1"}}}
			if got := p.createFlattenedEnvVars(); got != want {
				t.Errorf("got %q, want %q", got, want)
			}
		})
	}
}

func TestPrepareRejectsOldTargetOSName(t *testing.T) {
	p := &Provisioner{}
	err := p.Prepare(prepareRaw(t, map[string]interface{}{"target_os": "windows"}))
	if err == nil || !strings.Contains(err.Error(), "target_os") {
		t.Errorf("expected an error naming target_os, got %v", err)
	}
}
