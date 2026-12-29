package home

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

// Permission modes, as understood by the execution layer.
const (
	ApproveReads = "approve-reads"
	Auto         = "auto" // the backend judges; what it is not sure about is as with approve-reads
	ApproveAll   = "approve-all"
	DenyAll      = "deny-all"
)

// Kinds of action that can be allowed on top of approve-reads, as in
// "approve-reads+fetch". The names are those of the Agent Client Protocol.
var ActionKinds = []string{"edit", "delete", "move", "execute", "fetch"}

// SplitPermissions separates a permission mode from the kinds added to it.
func SplitPermissions(p string) (mode string, kinds []string, err error) {
	parts := strings.Split(p, "+")
	mode, kinds = parts[0], parts[1:]
	if !slices.Contains([]string{ApproveReads, Auto, ApproveAll, DenyAll}, mode) {
		return "", nil, fmt.Errorf("unknown permissions %q, want approve-reads, auto, approve-all or deny-all", p)
	}
	for _, k := range kinds {
		if !slices.Contains(ActionKinds, k) {
			return "", nil, fmt.Errorf("unknown action %q, want %s", k, strings.Join(ActionKinds, ", "))
		}
	}
	if len(kinds) > 0 && mode != ApproveReads {
		return "", nil, fmt.Errorf("permissions %q: only approve-reads can be extended", p)
	}
	return mode, kinds, nil
}

type Config struct {
	DefaultBackend string                   `toml:"default_backend"`
	Permissions    string                   `toml:"permissions"`
	TurnTimeout    Duration                 `toml:"turn_timeout"`
	WarmTTL        Duration                 `toml:"warm_ttl"`
	Backends       map[string]BackendConfig `toml:"backends"`
	Memory         MemoryConfig             `toml:"memory"`
	Handoff        HandoffConfig            `toml:"handoff"`
	Server         ServerConfig             `toml:"server"`
	Amai           AmaiConfig               `toml:"amai"`
	MCP            map[string]MCPConfig     `toml:"mcp"`
	// TrustedProjects are directories whose skills the agent may follow.
	TrustedProjects []string `toml:"trusted_projects"`
}

type BackendConfig struct {
	Model      string            `toml:"model"`
	Executable string            `toml:"executable"` // use this CLI instead of the bundled or detected one
	Argv       []string          `toml:"argv"`       // custom ACP agent
	Env        map[string]string `toml:"env"`
}

type MemoryConfig struct {
	AutoExtract    bool   `toml:"auto_extract"`
	ExtractBackend string `toml:"extract_backend"`
	ExtractModel   string `toml:"extract_model"`
	RecallLimit    int    `toml:"recall_limit"`
	RecallChars    int    `toml:"recall_chars"`
	PinnedChars    int    `toml:"pinned_chars"`
}

type HandoffConfig struct {
	Chars int `toml:"chars"`
}

type ServerConfig struct {
	Listen string `toml:"listen"` // this machine only
	Remote string `toml:"remote"` // paired clients on other devices, over TLS; empty: off
}

// AmaiConfig connects the optional Amai personal-memory MCP server.
type AmaiConfig struct {
	Enabled     bool     `toml:"enabled"`
	Command     []string `toml:"command"`     // local: stdio MCP server
	URL         string   `toml:"url"`         // remote: streamable HTTP MCP endpoint
	Fingerprint string   `toml:"fingerprint"` // SHA-256 of the certificate at url, if it is self-signed
	TokenFile   string   `toml:"token_file"`  // bearer token for url, relative to credentials/
}

// MCPConfig is a tool server that every backend gets.
type MCPConfig struct {
	Command   []string          `toml:"command"`    // on this machine: stdio MCP server
	Env       map[string]string `toml:"env"`        // for command; nothing secret
	URL       string            `toml:"url"`        // or elsewhere: streamable HTTP MCP endpoint
	TokenFile string            `toml:"token_file"` // bearer token for url, relative to credentials/
	// Secrets are files, relative to credentials/, by the variable (command) or
	// the HTTP header (url) that gets their content.
	Secrets map[string]string `toml:"secrets"`
	Approve []string          `toml:"approve"` // tools that run without asking
}

// mcpName keeps names readable in the full tool names mcp__<server>__<tool>,
// and leaves no doubt where one part ends.
var mcpName = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

// The servers that are not configured under [mcp].
var reservedMCP = []string{"amai-agent", "amai"}

func (c MCPConfig) check(name string) error {
	switch {
	case !mcpName.MatchString(name) || len(name) > 32:
		return errors.New("a name consists of up to 32 lower-case letters, digits and single hyphens")
	case slices.Contains(reservedMCP, name):
		return errors.New("this name is taken; choose another one")
	case (len(c.Command) == 0) == (c.URL == ""):
		return errors.New("needs exactly one of command or url")
	case c.URL == "":
		if c.TokenFile != "" {
			return errors.New("token_file belongs to a url; use secrets for a command")
		}
		for key := range c.Secrets {
			if _, twice := c.Env[key]; twice {
				return fmt.Errorf("%s is both in env and in secrets", key)
			}
		}
		return nil
	case len(c.Env) > 0:
		return errors.New("env belongs to a command")
	}
	u, err := url.Parse(c.URL)
	if err != nil || u.Host == "" || u.Scheme != "https" && u.Scheme != "http" {
		return errors.New("url must start with https:// or http://")
	}
	if u.User != nil {
		return errors.New("a password does not belong into the url; use token_file or secrets")
	}
	if secret := c.TokenFile != "" || len(c.Secrets) > 0; secret && u.Scheme == "http" && !loopback(u.Hostname()) {
		return errors.New("secrets are only sent over https, or to this machine")
	}
	return nil
}

func loopback(host string) bool { return host == "localhost" || net.ParseIP(host).IsLoopback() }

// Duration is a time.Duration written as "30m" in TOML.
type Duration time.Duration

func (d *Duration) UnmarshalText(text []byte) error {
	v, err := time.ParseDuration(string(text))
	if err == nil && v <= 0 {
		err = fmt.Errorf("duration %q must be positive", text)
	}
	*d = Duration(v)
	return err
}

// Defaults returns the configuration used when nothing is set.
func Defaults() Config {
	return Config{
		DefaultBackend: "claude",
		Permissions:    ApproveReads,
		TurnTimeout:    Duration(30 * time.Minute),
		WarmTTL:        Duration(2 * time.Minute),
		Backends:       map[string]BackendConfig{},
		Memory: MemoryConfig{
			AutoExtract: true, RecallLimit: 6, RecallChars: 4000, PinnedChars: 6000,
		},
		Handoff: HandoffConfig{Chars: 24000},
		Server:  ServerConfig{Listen: "127.0.0.1:7717"},
	}
}

const configTemplate = `# Amai Agent configuration. Commented values are the defaults.

# default_backend = "claude"        # claude | codex | pi | a name defined under [backends]
# permissions = "approve-reads"     # approve-reads (ask about the rest) | approve-all | deny-all; not for jobs
# turn_timeout = "30m"
# warm_ttl = "2m"                   # how long an idle execution process stays warm
# trusted_projects = ["~/code/app"] # use the skills in their .agents/skills and .claude/skills

# [backends.claude]
# model = ""                        # empty: the backend's own default
# executable = ""                   # empty: claude on PATH, else the bundled one

# [memory]
# auto_extract = true               # extract long-term memory when a chat ends
# extract_backend = ""              # empty: the session's backend
# extract_model = ""                # empty: haiku for claude, else the backend default

# [server]
# listen = "127.0.0.1:7717"          # for programs on this machine
# remote = ""                       # for paired clients on other devices, such as "0.0.0.0:7718"

# [amai]                            # optional personal memory from Amai
# enabled = false
# command = ["/Applications/Amai.app/Contents/MacOS/amai-mcp", "--client", "amai-agent"]
# url = ""                          # or a remote MCP endpoint
# fingerprint = ""                  # SHA-256 of its certificate, if that is self-signed
# token_file = "amai.token"         # looked up in credentials/

# [mcp.example]                     # a tool server for every backend; "amai-agent mcp list" checks them
# command = ["npx", "-y", "some-mcp-server"]
# env = { REGION = "eu" }
# secrets = { API_KEY = "example-key" }  # variable = file in credentials/
# url = ""                          # or a remote MCP endpoint, with token_file as above
# approve = ["search"]              # tools that run without asking
`

// LoadConfig reads config.toml over the defaults, creating a commented template
// on first use. Unknown keys are an error so that typos do not pass silently.
func (h Home) LoadConfig() (Config, error) {
	cfg := Defaults()
	data, err := os.ReadFile(h.ConfigFile())
	if errors.Is(err, os.ErrNotExist) {
		return cfg, WriteFile(h.ConfigFile(), []byte(configTemplate), 0o600)
	}
	if err != nil {
		return cfg, err
	}
	return h.parseConfig(data)
}

func (h Home) parseConfig(data []byte) (Config, error) {
	cfg := Defaults()
	meta, err := toml.Decode(string(data), &cfg)
	if err != nil {
		return cfg, fmt.Errorf("%s: %w", h.ConfigFile(), err)
	}
	if extra := meta.Undecoded(); len(extra) > 0 {
		keys := make([]string, len(extra))
		for i, k := range extra {
			keys[i] = k.String()
		}
		return cfg, fmt.Errorf("%s: unknown keys: %s", h.ConfigFile(), strings.Join(keys, ", "))
	}
	if _, _, err := SplitPermissions(cfg.Permissions); err != nil {
		return cfg, fmt.Errorf("%s: %w", h.ConfigFile(), err)
	}
	if err := CheckListen(cfg.Server.Listen); err != nil {
		return cfg, fmt.Errorf("%s: [server] %w", h.ConfigFile(), err)
	}
	if _, _, err := net.SplitHostPort(cfg.Server.Remote); cfg.Server.Remote != "" && err != nil {
		return cfg, fmt.Errorf("%s: [server] remote: %w", h.ConfigFile(), err)
	}
	if cfg.Amai.Enabled && (len(cfg.Amai.Command) == 0) == (cfg.Amai.URL == "") {
		return cfg, fmt.Errorf("%s: [amai] needs exactly one of command or url", h.ConfigFile())
	}
	if cfg.Amai.Fingerprint != "" && !strings.HasPrefix(cfg.Amai.URL, "https://") {
		return cfg, fmt.Errorf("%s: [amai] fingerprint belongs to a url with https://", h.ConfigFile())
	}
	for _, p := range cfg.TrustedProjects {
		if !filepath.IsAbs(h.Expand(p)) {
			return cfg, fmt.Errorf("%s: trusted_projects: %q is not an absolute path", h.ConfigFile(), p)
		}
	}
	for name, m := range cfg.MCP {
		if err := m.check(name); err != nil {
			return cfg, fmt.Errorf("%s: [mcp.%s] %w", h.ConfigFile(), name, err)
		}
	}
	return cfg, nil
}

// CheckListen refuses to offer the API without encryption to other machines.
func CheckListen(address string) error {
	if address == "off" {
		return nil
	}
	host, _, err := net.SplitHostPort(address)
	if err == nil && (loopback(host)) {
		return nil
	}
	return fmt.Errorf("listen %q: this is for programs on this machine, such as 127.0.0.1:7717; `remote` is for other devices", address)
}
