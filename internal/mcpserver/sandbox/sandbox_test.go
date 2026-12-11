package sandbox

import (
	"errors"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/landlock-lsm/go-landlock/landlock"
)

func TestParseMode(t *testing.T) {
	cases := map[string]Mode{
		"":            ModeBestEffort,
		"best-effort": ModeBestEffort,
		"Required":    ModeRequired,
		" off ":       ModeOff,
	}
	for in, want := range cases {
		got, err := ParseMode(in)
		if err != nil || got != want {
			t.Errorf("ParseMode(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	if _, err := ParseMode("on"); err == nil {
		t.Error("ParseMode(\"on\") should fail")
	}
}

func grantFor(gs []Grant, path string) (Grant, bool) {
	for _, g := range gs {
		if g.Path == path {
			return g, true
		}
	}
	return Grant{}, false
}

func TestFilesystemPolicyOnlyGrantsRoot(t *testing.T) {
	root := t.TempDir()
	gs, err := FilesystemPolicy(root, Extra{}).Resolve()
	if err != nil {
		t.Fatal(err)
	}
	if len(gs) != 1 {
		t.Fatalf("want exactly the root grant, got %+v", gs)
	}
	if gs[0].Path != root || gs[0].Access != ReadWrite || gs[0].File {
		t.Errorf("root grant = %+v", gs[0])
	}
}

func TestShellPolicy(t *testing.T) {
	ws := t.TempDir()
	gs, err := ShellPolicy(ws, "", Extra{}).Resolve()
	if err != nil {
		t.Fatal(err)
	}
	g, ok := grantFor(gs, ws)
	if !ok || g.Access != ReadWrite || g.File {
		t.Errorf("workspace grant = %+v, %v", g, ok)
	}
	// /usr exists on every Linux CI runner and must be read-only.
	if g, ok := grantFor(gs, "/usr"); ok && g.Access != ReadOnly {
		t.Errorf("/usr must be read-only, got %+v", g)
	}
	if _, err := os.Stat("/dev/null"); err == nil {
		g, ok := grantFor(gs, "/dev/null")
		if !ok || !g.File || g.Access != ReadWrite {
			t.Errorf("/dev/null grant = %+v, %v", g, ok)
		}
	}
	// Nothing outside the workspace, /tmp and devices may be writable.
	for _, g := range gs {
		if g.Access != ReadWrite {
			continue
		}
		if g.Path == ws || g.Path == "/tmp" || strings.HasPrefix(g.Path, "/dev/") {
			continue
		}
		t.Errorf("unexpected writable grant %+v", g)
	}
	// / itself is never granted.
	for _, g := range gs {
		if g.Path == "/" {
			t.Errorf("policy grants /")
		}
	}
}

func TestShellPolicyHome(t *testing.T) {
	ws := t.TempDir()
	home := t.TempDir()
	gs, err := ShellPolicy(ws, home, Extra{}).Resolve()
	if err != nil {
		t.Fatal(err)
	}
	if g, ok := grantFor(gs, home); !ok || g.Access != ReadOnly {
		t.Errorf("home grant = %+v, %v; want read-only", g, ok)
	}
	for _, h := range []string{"", "/", "//"} {
		gs, err := ShellPolicy(ws, h, Extra{}).Resolve()
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := grantFor(gs, "/"); ok {
			t.Errorf("home %q granted /", h)
		}
	}
	// A missing home is skipped, not an error.
	if _, err := ShellPolicy(ws, filepath.Join(home, "gone"), Extra{}).Resolve(); err != nil {
		t.Errorf("missing home: %v", err)
	}
}

func TestResolveDropsMissingOptionalAndRejectsMissingRequired(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "nope")
	p := Policy{Grants: []Grant{
		{Path: dir, Access: ReadWrite},
		{Path: missing, Access: ReadOnly, Optional: true},
	}}
	gs, err := p.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	if len(gs) != 1 || gs[0].Path != dir {
		t.Errorf("got %+v", gs)
	}

	p.Grants = append(p.Grants, Grant{Path: missing, Access: ReadOnly})
	if _, err := p.Resolve(); err == nil || !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing required path: err = %v", err)
	}
	if _, err := (Policy{Grants: []Grant{{Path: " "}}}).Resolve(); err == nil {
		t.Error("empty path should fail")
	}
}

func TestResolveMarksFilesAndMakesPathsAbsolute(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "f")
	if err := os.WriteFile(f, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	gs, err := (Policy{Grants: []Grant{{Path: "f", Access: ReadOnly}, {Path: ".", Access: ReadWrite}}}).Resolve()
	if err != nil {
		t.Fatal(err)
	}
	if gs[0].Path != f || !gs[0].File {
		t.Errorf("file grant = %+v", gs[0])
	}
	if gs[1].Path != dir || gs[1].File {
		t.Errorf("dir grant = %+v", gs[1])
	}
}

func TestExtrasAreRequired(t *testing.T) {
	root := t.TempDir()
	ro := t.TempDir()
	gs, err := FilesystemPolicy(root, Extra{RO: []string{ro}}).Resolve()
	if err != nil {
		t.Fatal(err)
	}
	if g, ok := grantFor(gs, ro); !ok || g.Access != ReadOnly {
		t.Errorf("extra ro grant = %+v, %v", g, ok)
	}
	_, err = FilesystemPolicy(root, Extra{RW: []string{filepath.Join(root, "typo")}}).Resolve()
	if err == nil {
		t.Error("a missing -sandbox-rw path should fail")
	}
}

func TestRulesOnePerGrant(t *testing.T) {
	gs := []Grant{
		{Path: "/a", Access: ReadWrite},
		{Path: "/b", Access: ReadOnly},
		{Path: "/dev/null", Access: ReadWrite, File: true},
		{Path: "/dev/urandom", Access: ReadOnly, File: true, Optional: true},
	}
	rs := rules(gs)
	if len(rs) != len(gs) {
		t.Fatalf("got %d rules for %d grants", len(rs), len(gs))
	}
	want := []landlock.FSRule{
		landlock.RWDirs("/a").WithRefer(),
		landlock.RODirs("/b"),
		landlock.RWFiles("/dev/null"),
		landlock.ROFiles("/dev/urandom").IgnoreIfMissing(),
	}
	for i := range want {
		got, ok := rs[i].(landlock.FSRule)
		if !ok {
			t.Fatalf("rule %d is %T", i, rs[i])
		}
		if got.String() != want[i].String() {
			t.Errorf("rule %d = %s, want %s", i, got, want[i])
		}
	}
}

func TestConfigHandlesNoNetwork(t *testing.T) {
	c := config()
	if c.HandledAccessNet != 0 {
		t.Errorf("network rights must stay unhandled, got %v", c.HandledAccessNet)
	}
	if c.HandledAccessFS == 0 {
		t.Error("filesystem rights must be handled")
	}
}

// stub swaps the kernel probe and the restrict call for the test's duration.
func stub(t *testing.T, abi int, abiErr, restrictErr error) *int {
	t.Helper()
	calls := 0
	oldABI, oldRestrict := abiVersion, restrict
	abiVersion = func() (int, error) { return abi, abiErr }
	restrict = func([]landlock.Rule) error { calls++; return restrictErr }
	t.Cleanup(func() { abiVersion, restrict = oldABI, oldRestrict })
	return &calls
}

func TestApplyModes(t *testing.T) {
	root := t.TempDir()
	p := FilesystemPolicy(root, Extra{})

	t.Run("off skips everything", func(t *testing.T) {
		calls := stub(t, 7, nil, nil)
		res, err := Apply(ModeOff, p)
		if err != nil || res.Enforced || *calls != 0 {
			t.Errorf("res=%+v err=%v calls=%d", res, err, *calls)
		}
	})
	t.Run("enforced", func(t *testing.T) {
		calls := stub(t, 7, nil, nil)
		res, err := Apply(ModeBestEffort, p)
		if err != nil || !res.Enforced || res.ABI != 7 || *calls != 1 {
			t.Errorf("res=%+v err=%v calls=%d", res, err, *calls)
		}
	})
	t.Run("best-effort without landlock carries on", func(t *testing.T) {
		calls := stub(t, 0, errors.New("ENOSYS"), nil)
		res, err := Apply(ModeBestEffort, p)
		if err != nil || res.Enforced || *calls != 0 || !strings.Contains(res.Reason, "not available") {
			t.Errorf("res=%+v err=%v calls=%d", res, err, *calls)
		}
	})
	t.Run("required without landlock fails", func(t *testing.T) {
		stub(t, 0, errors.New("ENOSYS"), nil)
		if _, err := Apply(ModeRequired, p); err == nil {
			t.Error("want error")
		}
	})
	t.Run("restrict failure", func(t *testing.T) {
		stub(t, 7, nil, errors.New("EPERM"))
		if res, err := Apply(ModeBestEffort, p); err != nil || res.Enforced {
			t.Errorf("best-effort: res=%+v err=%v", res, err)
		}
		if _, err := Apply(ModeRequired, p); err == nil {
			t.Error("required: want error")
		}
	})
	t.Run("bad policy fails even in best-effort", func(t *testing.T) {
		stub(t, 7, nil, nil)
		bad := FilesystemPolicy(filepath.Join(root, "missing"), Extra{})
		if _, err := Apply(ModeBestEffort, bad); err == nil {
			t.Error("want error")
		}
	})
}

func TestFlags(t *testing.T) {
	fs := flag.NewFlagSet("x", flag.ContinueOnError)
	f := RegisterFlagsOn(fs)
	if err := fs.Parse([]string{"-sandbox=required", "-sandbox-ro=/a,/b", "-sandbox-ro", "/c", "-sandbox-rw", "/d"}); err != nil {
		t.Fatal(err)
	}
	m, e, err := f.Parse()
	if err != nil {
		t.Fatal(err)
	}
	if m != ModeRequired || strings.Join(e.RO, " ") != "/a /b /c" || strings.Join(e.RW, " ") != "/d" {
		t.Errorf("mode=%s extra=%+v", m, e)
	}

	fs = flag.NewFlagSet("y", flag.ContinueOnError)
	f = RegisterFlagsOn(fs)
	_ = fs.Parse(nil)
	if m, _, _ := f.Parse(); m != ModeBestEffort {
		t.Errorf("default mode = %s", m)
	}
}

func TestDescribe(t *testing.T) {
	got := Describe([]Grant{{Path: "/w", Access: ReadWrite}, {Path: "/usr"}})
	if got != "rw=[/w] ro=[/usr]" {
		t.Errorf("Describe = %q", got)
	}
}
