// Package sandbox restricts an MCP server process's filesystem access with
// Landlock (Linux 5.13+). A server calls Apply once at startup, after it has
// opened its log file and prepared its root directory and before it serves any
// request. The restriction covers the server and every process it starts, and
// it cannot be lifted.
//
// Landlock is defence in depth. The servers already confine paths in Go
// (filesystem's containment checks, shellserver's working-dir resolution) and
// normally run inside a locked-down container. Landlock adds a kernel-enforced
// boundary underneath both, so a symlink race in the filesystem server, or a
// shell command that cds to /, still cannot touch files outside the configured
// roots.
//
// Kernels without Landlock are handled by Mode: required (the default)
// refuses to start, best-effort logs a warning and carries on, off skips it
// entirely.
package sandbox

import (
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"

	"github.com/landlock-lsm/go-landlock/landlock"
	llsys "github.com/landlock-lsm/go-landlock/landlock/syscall"
)

// Mode selects what happens when the sandbox cannot be enforced.
type Mode string

const (
	// ModeBestEffort enforces as much as the kernel supports and logs a
	// warning when Landlock is missing.
	ModeBestEffort Mode = "best-effort"
	// ModeRequired refuses to start unless Landlock is enforced. This is the
	// default.
	ModeRequired Mode = "required"
	// ModeOff disables the sandbox.
	ModeOff Mode = "off"
)

// ParseMode accepts "required", "best-effort" or "off" (case-insensitive).
// An empty string means required, the safest choice.
func ParseMode(s string) (Mode, error) {
	switch Mode(strings.ToLower(strings.TrimSpace(s))) {
	case "", ModeRequired:
		return ModeRequired, nil
	case ModeBestEffort:
		return ModeBestEffort, nil
	case ModeOff:
		return ModeOff, nil
	}
	return "", fmt.Errorf("invalid sandbox mode %q (want best-effort, required or off)", s)
}

// Access is the kind of access a Grant allows.
type Access int

const (
	// ReadOnly allows reading files, listing directories and executing files.
	ReadOnly Access = iota
	// ReadWrite additionally allows creating, writing, truncating, removing
	// and renaming within the hierarchy.
	ReadWrite
)

func (a Access) String() string {
	if a == ReadWrite {
		return "rw"
	}
	return "ro"
}

// Grant allows access to one file hierarchy (or one file when File is set).
type Grant struct {
	Path   string
	Access Access
	// File marks a single non-directory path such as /dev/null. Landlock
	// rejects directory-only rights on files, so these use the file rights.
	File bool
	// Optional grants are dropped when the path does not exist, so one
	// system-path list works across distributions (/lib64, /lib32, ...).
	// A missing non-optional path is an error.
	Optional bool
}

// Policy is the full set of grants for one server process. Everything not
// granted is denied once the policy is applied.
type Policy struct {
	Name   string
	Grants []Grant
}

// Extra holds operator-supplied additions from the -sandbox-ro and
// -sandbox-rw flags. Extras are not optional: a typo should fail loudly.
type Extra struct {
	RO []string
	RW []string
}

// shellSystemRO are read-only (and executable) hierarchies a shell and the
// usual tools need: binaries, shared libraries, /etc for resolv.conf, CA
// certificates and passwd lookups, and /proc for tools that read
// /proc/self. The home directory is handled separately (see ShellPolicy).
var shellSystemRO = []string{
	"/usr", "/bin", "/sbin",
	"/lib", "/lib32", "/lib64", "/libx32",
	"/etc", "/opt", "/proc",
}

// shellDeviceRW are character devices shells write to or read from.
var shellDeviceRW = []string{"/dev/null", "/dev/zero", "/dev/full"}

// shellDeviceRO are read-only character devices (randomness).
var shellDeviceRO = []string{"/dev/random", "/dev/urandom"}

// FilesystemPolicy confines mcp-filesystem to its root directory. The server
// itself needs nothing else after startup: its log file is already open and
// file descriptors stay usable under Landlock.
func FilesystemPolicy(root string, extra Extra) Policy {
	p := Policy{Name: "mcp-filesystem"}
	p.Grants = append(p.Grants, Grant{Path: root, Access: ReadWrite})
	p.Grants = append(p.Grants, extra.grants()...)
	return p
}

// ShellPolicy confines mcp-shell and every command it runs to the workspace
// (read-write), /tmp (read-write if present), a few device files and
// read-only system paths.
//
// home, when not empty or "/", is granted read-only. mcp-shell passes it only
// with -sandbox-home (off by default), because a home directory may hold
// credentials and nothing here can tell whether the server runs inside a
// container. Without it, git still works when home has no git config, but
// exits when ~/.gitconfig exists and cannot be read (EACCES is fatal, ENOENT
// is not).
func ShellPolicy(workspace, home string, extra Extra) Policy {
	p := Policy{Name: "mcp-shell"}
	p.Grants = append(p.Grants,
		Grant{Path: workspace, Access: ReadWrite},
		Grant{Path: "/tmp", Access: ReadWrite, Optional: true},
	)
	if h := filepath.Clean(home); home != "" && h != "/" {
		p.Grants = append(p.Grants, Grant{Path: h, Access: ReadOnly, Optional: true})
	}
	for _, d := range shellSystemRO {
		p.Grants = append(p.Grants, Grant{Path: d, Access: ReadOnly, Optional: true})
	}
	for _, d := range shellDeviceRW {
		p.Grants = append(p.Grants, Grant{Path: d, Access: ReadWrite, File: true, Optional: true})
	}
	for _, d := range shellDeviceRO {
		p.Grants = append(p.Grants, Grant{Path: d, Access: ReadOnly, File: true, Optional: true})
	}
	p.Grants = append(p.Grants, extra.grants()...)
	return p
}

func (e Extra) grants() []Grant {
	var gs []Grant
	for _, p := range e.RO {
		gs = append(gs, Grant{Path: p, Access: ReadOnly})
	}
	for _, p := range e.RW {
		gs = append(gs, Grant{Path: p, Access: ReadWrite})
	}
	return gs
}

// Resolve makes every path absolute and clean, drops optional grants whose
// path does not exist, and marks non-directories as File grants. It returns
// an error for a missing required path or an empty one.
func (p Policy) Resolve() ([]Grant, error) {
	out := make([]Grant, 0, len(p.Grants))
	for _, g := range p.Grants {
		if strings.TrimSpace(g.Path) == "" {
			return nil, errors.New("sandbox: empty path in policy")
		}
		abs, err := filepath.Abs(g.Path)
		if err != nil {
			return nil, fmt.Errorf("sandbox: %s: %w", g.Path, err)
		}
		g.Path = abs
		info, err := os.Stat(abs)
		if err != nil {
			if g.Optional && errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("sandbox: %s: %w", abs, err)
		}
		if !info.IsDir() {
			g.File = true
		}
		out = append(out, g)
	}
	return out, nil
}

// rules turns resolved grants into Landlock rules. Read-write directories
// also get the "refer" right so mv and git can rename across directories
// inside them; without it those renames fail with EXDEV.
func rules(grants []Grant) []landlock.Rule {
	rs := make([]landlock.Rule, 0, len(grants))
	for _, g := range grants {
		var r landlock.FSRule
		switch {
		case g.File && g.Access == ReadWrite:
			r = landlock.RWFiles(g.Path)
		case g.File:
			r = landlock.ROFiles(g.Path)
		case g.Access == ReadWrite:
			r = landlock.RWDirs(g.Path).WithRefer()
		default:
			r = landlock.RODirs(g.Path)
		}
		if g.Optional {
			r = r.IgnoreIfMissing()
		}
		rs = append(rs, r)
	}
	return rs
}

// config is the Landlock configuration the servers use: every filesystem
// right and IPC scope go-landlock knows, but no network rights. Network
// egress is the container network's job (network_mode none, squid), and
// Landlock's TCP rules would also block the proxy connection.
func config() landlock.Config {
	c := landlock.V11
	c.HandledAccessNet = 0
	return c.BestEffort()
}

// Result describes what Apply did.
type Result struct {
	// Enforced is true when a Landlock domain was installed.
	Enforced bool
	// ABI is the kernel's Landlock ABI version (0 when unavailable).
	ABI int
	// Reason explains why the sandbox is not enforced.
	Reason string
	// Grants are the grants that were applied (or would have been).
	Grants []Grant
}

// abiVersion is swapped in tests.
var abiVersion = llsys.LandlockGetABIVersion

// restrict is swapped in tests so unit tests never sandbox the test binary.
var restrict = func(rs []landlock.Rule) error { return config().Restrict(rs...) }

// Apply enforces the policy on the current process according to mode and logs
// one line saying what happened. It returns an error when the policy is
// invalid, or when mode is required and Landlock cannot be enforced.
func Apply(mode Mode, p Policy) (Result, error) {
	if mode == ModeOff {
		log.Printf("sandbox: disabled (-sandbox=off); %s runs without a Landlock filesystem sandbox", p.Name)
		return Result{Reason: "disabled"}, nil
	}

	grants, err := p.Resolve()
	if err != nil {
		return Result{}, err
	}
	res := Result{Grants: grants}

	abi, err := abiVersion()
	if err != nil || abi < 1 {
		res.Reason = "Landlock is not available on this kernel"
		if err != nil {
			res.Reason += " (" + err.Error() + ")"
		}
		if mode == ModeRequired {
			return res, fmt.Errorf("sandbox: %s and -sandbox=required", res.Reason)
		}
		log.Printf("sandbox: WARNING %s; %s runs WITHOUT a filesystem sandbox because -sandbox=best-effort", res.Reason, p.Name)
		return res, nil
	}
	res.ABI = abi

	if err := restrict(rules(grants)); err != nil {
		res.Reason = err.Error()
		if mode == ModeRequired {
			return res, fmt.Errorf("sandbox: enforcing Landlock: %w", err)
		}
		log.Printf("sandbox: WARNING enforcing Landlock failed (%v); %s runs WITHOUT a filesystem sandbox", err, p.Name)
		return res, nil
	}
	res.Enforced = true
	log.Printf("sandbox: Landlock enforced for %s (kernel ABI v%d): %s", p.Name, abi, Describe(grants))
	return res, nil
}

// Describe renders grants as "rw=[...] ro=[...]" for log lines.
func Describe(grants []Grant) string {
	var rw, ro []string
	for _, g := range grants {
		if g.Access == ReadWrite {
			rw = append(rw, g.Path)
		} else {
			ro = append(ro, g.Path)
		}
	}
	return fmt.Sprintf("rw=[%s] ro=[%s]", strings.Join(rw, " "), strings.Join(ro, " "))
}

// Flags are the sandbox command-line flags shared by mcp-filesystem and
// mcp-shell.
type Flags struct {
	Mode *string
	RO   *pathList
	RW   *pathList
}

// RegisterFlags registers -sandbox, -sandbox-ro and -sandbox-rw on the
// default flag set. Call before flag.Parse.
func RegisterFlags() *Flags {
	return RegisterFlagsOn(flag.CommandLine)
}

// RegisterFlagsOn is RegisterFlags for a specific FlagSet.
func RegisterFlagsOn(fs *flag.FlagSet) *Flags {
	f := &Flags{RO: &pathList{}, RW: &pathList{}}
	f.Mode = fs.String("sandbox", string(ModeRequired),
		"Landlock filesystem sandbox: required (refuse to start without Landlock), best-effort (warn and run unsandboxed without it) or off")
	fs.Var(f.RO, "sandbox-ro", "Extra path the sandbox allows read-only (repeatable or comma-separated)")
	fs.Var(f.RW, "sandbox-rw", "Extra path the sandbox allows read-write (repeatable or comma-separated)")
	return f
}

// Parse returns the mode and extra paths from parsed flags.
func (f *Flags) Parse() (Mode, Extra, error) {
	m, err := ParseMode(*f.Mode)
	if err != nil {
		return "", Extra{}, err
	}
	return m, Extra{RO: *f.RO, RW: *f.RW}, nil
}

type pathList []string

func (p *pathList) String() string { return strings.Join(*p, ",") }

func (p *pathList) Set(v string) error {
	for _, s := range strings.Split(v, ",") {
		if s = strings.TrimSpace(s); s != "" {
			*p = append(*p, s)
		}
	}
	return nil
}
