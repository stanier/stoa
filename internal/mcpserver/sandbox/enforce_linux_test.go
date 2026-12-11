//go:build linux

package sandbox

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	llsys "github.com/landlock-lsm/go-landlock/landlock/syscall"
)

// Landlock cannot be lifted once applied, so these tests run the sandboxed
// half in a child copy of the test binary. The parent creates the directories,
// starts the child with -test.run pointing at TestEnforceChild and the paths in
// the environment, and checks it passed.

const childEnv = "STOA_SANDBOX_TEST_CHILD"

func requireLandlock(t *testing.T) {
	t.Helper()
	if v, err := llsys.LandlockGetABIVersion(); err != nil || v < 1 {
		t.Skipf("Landlock not available on this kernel (abi=%d, err=%v)", v, err)
	}
}

func runChild(t *testing.T, scenario string, env ...string) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestEnforceChild$", "-test.v")
	cmd.Env = append(os.Environ(), append(env, childEnv+"="+scenario)...)
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "CHILD-OK") {
		t.Fatalf("sandboxed child %s failed: %v\n%s", scenario, err, out)
	}
}

func setup(t *testing.T, outside string) (root, _, secret string) {
	t.Helper()
	root = t.TempDir()
	secret = filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(secret, []byte("top secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "inside.txt"), []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	return root, outside, secret
}

func TestEnforceFilesystemPolicy(t *testing.T) {
	requireLandlock(t)
	root, outside, secret := setup(t, t.TempDir())
	runChild(t, "filesystem", "ROOT="+root, "OUTSIDE="+outside, "SECRET="+secret)
}

func TestEnforceShellPolicy(t *testing.T) {
	requireLandlock(t)
	if _, err := exec.LookPath("cat"); err != nil {
		t.Skip("cat not on PATH")
	}
	// The shell policy grants /tmp, so the "outside" directory must live
	// somewhere else: next to the test binary's working directory.
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if wd == "/tmp" || strings.HasPrefix(wd, "/tmp/") {
		t.Skip("working directory is under /tmp, which the shell policy grants")
	}
	outsideDir, err := os.MkdirTemp(wd, "sandbox-outside-")
	if err != nil {
		t.Skipf("cannot create a directory outside /tmp: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(outsideDir) })
	root, outside, secret := setup(t, outsideDir)
	runChild(t, "shell", "ROOT="+root, "OUTSIDE="+outside, "SECRET="+secret)
}

// TestEnforceChild is the sandboxed half. It does nothing unless started by
// one of the tests above.
func TestEnforceChild(t *testing.T) {
	scenario := os.Getenv(childEnv)
	if scenario == "" {
		t.Skip("only runs as a child of TestEnforce*")
	}
	root, outside, secret := os.Getenv("ROOT"), os.Getenv("OUTSIDE"), os.Getenv("SECRET")

	var p Policy
	switch scenario {
	case "filesystem":
		p = FilesystemPolicy(root, Extra{})
	case "shell":
		p = ShellPolicy(root, "", Extra{})
	default:
		t.Fatalf("unknown scenario %q", scenario)
	}
	res, err := Apply(ModeRequired, p)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Enforced {
		t.Fatalf("not enforced: %+v", res)
	}

	if err := checkInProcess(root, outside, secret); err != nil {
		t.Fatal(err)
	}
	if scenario == "shell" {
		if err := checkSubprocess(root, secret); err != nil {
			t.Fatal(err)
		}
	}
	fmt.Println("CHILD-OK")
}

func denied(err error) bool { return errors.Is(err, os.ErrPermission) }

func checkInProcess(root, outside, secret string) error {
	if b, err := os.ReadFile(filepath.Join(root, "inside.txt")); err != nil || string(b) != "hello" {
		return fmt.Errorf("read inside root: %q, %v", b, err)
	}
	if err := os.MkdirAll(filepath.Join(root, "a", "b"), 0o755); err != nil {
		return fmt.Errorf("mkdir inside root: %v", err)
	}
	newFile := filepath.Join(root, "a", "b", "new.txt")
	if err := os.WriteFile(newFile, []byte("x"), 0o600); err != nil {
		return fmt.Errorf("write inside root: %v", err)
	}
	// Rename across directories needs the "refer" right we grant.
	if err := os.Rename(newFile, filepath.Join(root, "moved.txt")); err != nil {
		return fmt.Errorf("rename across dirs inside root: %v", err)
	}

	if _, err := os.ReadFile(secret); !denied(err) {
		return fmt.Errorf("read outside root: want permission denied, got %v", err)
	}
	if err := os.WriteFile(filepath.Join(outside, "dropped.txt"), []byte("x"), 0o600); !denied(err) {
		return fmt.Errorf("write outside root: want permission denied, got %v", err)
	}
	if _, err := os.ReadDir(outside); !denied(err) {
		return fmt.Errorf("list outside root: want permission denied, got %v", err)
	}
	// A symlink inside the root that points out must not help.
	link := filepath.Join(root, "escape")
	if err := os.Symlink(secret, link); err != nil {
		return fmt.Errorf("symlink inside root: %v", err)
	}
	if _, err := os.ReadFile(link); !denied(err) {
		return fmt.Errorf("read through symlink: want permission denied, got %v", err)
	}
	// And renaming something out of the root is refused too.
	if err := os.Rename(filepath.Join(root, "moved.txt"), filepath.Join(outside, "moved.txt")); err == nil {
		return errors.New("rename out of root succeeded")
	}
	return nil
}

func checkSubprocess(root, secret string) error {
	// Commands the shell runs inherit the sandbox.
	out, err := exec.Command("cat", filepath.Join(root, "inside.txt")).CombinedOutput()
	if err != nil || string(out) != "hello" {
		return fmt.Errorf("cat inside workspace: %q, %v", out, err)
	}
	out, err = exec.Command("cat", secret).CombinedOutput()
	if err == nil || strings.Contains(string(out), "top secret") {
		return fmt.Errorf("cat outside workspace: want failure, got %q, %v", out, err)
	}
	if !strings.Contains(string(out), "Permission denied") {
		return fmt.Errorf("cat outside workspace: unexpected output %q", out)
	}
	// Writing to /dev/null keeps working.
	cmd := exec.Command("sh", "-c", "echo hi > /dev/null && echo ok")
	cmd.Dir = root
	if out, err := cmd.CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "ok" {
		return fmt.Errorf("sh with /dev/null: %q, %v", out, err)
	}
	return nil
}
