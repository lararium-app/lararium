// Package main — hearthd: the Lararium hearth daemon (M1: config + session
// loop + REPL). See docs/ARCHITECTURE.md §2.1, docs/PENATUS-SPEC.md.
package main

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/lararium-app/lararium/internal/backup"
	"github.com/lararium-app/lararium/internal/custos"
	"github.com/lararium-app/lararium/internal/devices"
	"github.com/lararium-app/lararium/internal/fasti"
	"github.com/lararium-app/lararium/internal/loop"
	"github.com/lararium-app/lararium/internal/nuntius"
	"github.com/lararium-app/lararium/internal/router"
	"github.com/lararium-app/lararium/internal/surface"
	internalweb "github.com/lararium-app/lararium/internal/web"
	"github.com/lararium-app/lararium/web"
)

// Config is the whole of lararium.yaml. Unknown keys are an ERROR (fasti
// lesson: silent config drift is how daemons start doing surprise things).
type Config struct {
	Hearth    HearthConfig        `yaml:"hearth"`
	Models    ModelsConfig        `yaml:"models"`
	Providers []ProviderConf      `yaml:"providers"`
	Serve     surface.ServeConfig `yaml:"serve"`
	// Nuntius is the Telegram bridge configuration (NUNTIUS-SPEC §4).
	Nuntius nuntius.Config `yaml:"nuntius"`
	// Custos configures the custody door client (CUSTOS-SPEC §6.4b).
	Custos CustosConfig `yaml:"custos"`
	// Backup configures backup sealing and identity (PENATUS §4.5.2a).
	Backup BackupConfig `yaml:"backup"`
	// Devices configures device rails (DEVICE-RAILS-SPEC).
	Devices DevicesConfig `yaml:"devices"`
	// Fasti configures the proactivity scheduler (PROACTIVITY-SPEC §3).
	Fasti fasti.Config `yaml:"fasti"`
	// Web configures the web fetch and browse tools (WEB-LAYER-SPEC).
	Web internalweb.Config `yaml:"web"`
}

type DevicesConfig struct {
	AutoApprove *bool `yaml:"auto_approve"`
}

func (d DevicesConfig) IsAutoApprove() bool {
	if d.AutoApprove == nil {
		return true
	}
	return *d.AutoApprove
}

type BackupConfig struct {
	EncryptTo []string `yaml:"encrypt_to"`
	Identity  string   `yaml:"identity"`
}

type HearthConfig struct {
	// Home is the persona root directory (contains SOUL.md, MEMORY.md, sessions/).
	Home string `yaml:"home"`
	// CompactionTriggerPct: when live context exceeds this share of the
	// probed window, compact before the next completion. Spec default 80.
	CompactionTriggerPct int `yaml:"compaction_trigger_pct"`
	// MaxTokens caps each generation (0 = provider default).
	MaxTokens int `yaml:"max_tokens"`
	// MaxToolCallsPerTurn caps EXECUTED tool calls per turn (fan-out guard,
	// #291; default 32 when 0). Sits beside the fixed 12-round loop cap:
	// rounds bound model calls, this bounds parallel calls inside them.
	// Excess calls are not run; the model gets a "not executed" result.
	MaxToolCallsPerTurn int `yaml:"max_tool_calls_per_turn"`
	// Name is the display name reported on GET /v1/health so clients can show
	// WHICH hearth they are talking to; empty means default to the machine
	// hostname at request time.
	Name string `yaml:"name"`
}

type ModelsConfig struct {
	// Default is the chain for normal chat turns.
	Default []string `yaml:"default"`
	// Compact is the chain for summarization turns (cheap model OK).
	Compact []string `yaml:"compact"`
}

type ProviderConf struct {
	// Ref format used by chains: "<name>/<model>" e.g. "local/llama-model".
	Name      string `yaml:"name"`
	BaseURL   string `yaml:"base_url"`
	APIKey    string `yaml:"api_key"`     // literal or env:VAR
	APIKeyEnv string `yaml:"api_key_env"` // preferred: name of env var
	// Think: false disables model-side reasoning chains on servers whose
	// chat template supports it (llama.cpp: enable_thinking=false).
	// Detection: template support is probed per provider at startup.
	Think *bool `yaml:"think"`
}

// LoadConfig reads and validates lararium.yaml.
func LoadConfig(path string) (*Config, error) {
	raw, err := os.ReadFile(path) //nolint:gosec // path is the --config flag or operator-set LARARIUM_CONFIG env: same trust as any CLI arg
	if err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	c := Config{
		Fasti: fasti.DefaultConfig(),
		Web:   internalweb.DefaultConfig(),
	}
	dec := yaml.NewDecoder(strings.NewReader(string(raw)))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	if err := c.Fasti.Validate(); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	if err := c.Web.Validate(); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	if c.Devices.AutoApprove == nil {
		t := true
		c.Devices.AutoApprove = &t
	}
	if c.Hearth.Home == "" {
		return nil, fmt.Errorf("config: hearth.home is required")
	}
	if len(c.Models.Default) == 0 {
		return nil, fmt.Errorf("config: models.default chain is empty")
	}
	if c.Hearth.CompactionTriggerPct <= 0 || c.Hearth.CompactionTriggerPct > 100 {
		c.Hearth.CompactionTriggerPct = 80
	}
	byName := map[string]bool{}
	for _, p := range c.Providers {
		if p.Name == "" || p.BaseURL == "" {
			return nil, fmt.Errorf("config: provider missing name or base_url")
		}
		if byName[p.Name] {
			return nil, fmt.Errorf("config: duplicate provider %q", p.Name)
		}
		byName[p.Name] = true
	}
	for _, chain := range [][]string{c.Models.Default, c.Models.Compact} {
		for _, ref := range chain {
			if !byName[providerOf(ref)] {
				return nil, fmt.Errorf("config: model ref %q names unknown provider", ref)
			}
		}
	}
	for _, recipientStr := range c.Backup.EncryptTo {
		if _, err := backup.ParseRecipient(recipientStr); err != nil {
			fmt.Fprintf(os.Stderr, "warning: config: invalid backup.encrypt_to recipient %q: %v\n", recipientStr, err)
		}
	}
	return &c, nil
}

func providerOf(ref string) string {
	if i := strings.IndexByte(ref, '/'); i >= 0 {
		return ref[:i]
	}
	return ref
}

func modelOf(ref string) string {
	if i := strings.IndexByte(ref, '/'); i >= 0 {
		return ref[i+1:]
	}
	return ""
}

func hoistGlobalFlags(args []string) ([]string, error) {
	var hoisted []string
	var rest []string
	stopped := false

	for i := 0; i < len(args); i++ {
		arg := args[i]
		if stopped {
			rest = append(rest, arg)
			continue
		}
		if arg == "--" {
			stopped = true
			rest = append(rest, arg)
			continue
		}

		flagName := ""
		if strings.HasPrefix(arg, "--") {
			flagName = arg[2:]
		} else if strings.HasPrefix(arg, "-") {
			flagName = arg[1:]
		}

		if flagName != "" {
			name := flagName
			hasEq := false
			if eq := strings.IndexByte(flagName, '='); eq >= 0 {
				name = flagName[:eq]
				hasEq = true
			}
			if name == "config" || name == "model" {
				if hasEq {
					hoisted = append(hoisted, arg)
					continue
				}
				tail := args[i+1:]
				if len(tail) == 0 {
					return nil, fmt.Errorf("flag needs an argument: %s", arg)
				}
				i++
				hoisted = append(hoisted, arg, tail[0])
				continue
			}
		}

		rest = append(rest, arg)
	}

	return append(hoisted, rest...), nil
}

// defaultConfigPath resolves the effective config path when -config was
// not given explicitly: $LARARIUM_CONFIG → ./lararium.yaml (if it
// exists) → systemPath (if it exists) → "lararium.yaml".
func defaultConfigPath(systemPath string) string {
	if e := os.Getenv("LARARIUM_CONFIG"); e != "" {
		return e
	}
	if _, err := os.Stat("lararium.yaml"); err == nil {
		return "lararium.yaml"
	}
	if _, err := os.Stat(systemPath); err == nil {
		return systemPath
	}
	return "lararium.yaml"
}

// flagWasSet reports whether -name appeared on the command line
// (call after flag.Parse).
func flagWasSet(name string) bool {
	set := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == name {
			set = true
		}
	})
	return set
}

func main() {
	// LARARIUM_CONFIG lets container images set the config path once;
	// the flag still wins when given.
	defaultCfg := cmp.Or(os.Getenv("LARARIUM_CONFIG"), "lararium.yaml")
	cfgPath := flag.String("config", defaultCfg, "path to lararium.yaml (default resolves $LARARIUM_CONFIG, ./lararium.yaml, then /etc/lararium/lararium.yaml)")
	modelFlag := flag.String("model", "", "override: model ref for this run")
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage: hearthd [options] [command]\n\nCommands:\n  serve\n  setup\n  token create <label> [--expires-in <duration>] | revoke [--by-label] <id-prefix-or-label> | list\n  keys list|set|rm\n  pair\n  devices list|forget <id>|forget --all\n  backup create|list|verify|extract-config\n  restore <file> --to <dir> | --replace <dir> --yes [--no-safety]\n  job add|list|pause|resume|remove|run|edit\n  goal new|list|pause|resume|cancel|close\n\n%s\n\nOptions:\n", backup.SecretsHonestyLine)
		flag.PrintDefaults()
	}

	hoisted, err := hoistGlobalFlags(os.Args[1:])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		flag.Usage()
		os.Exit(2)
	}
	os.Args = append(os.Args[:1], hoisted...)
	flag.Parse()

	// Subcommands run outside the serve directory (notably docker exec
	// from WORKDIR /hearth) must resolve the same config serve does;
	// an explicit -config still wins over the whole chain (#282).
	if !flagWasSet("config") {
		*cfgPath = defaultConfigPath("/etc/lararium/lararium.yaml")
	}

	args := flag.Args()
	if len(args) > 0 {
		switch args[0] {
		case "serve":
			if hasHelpFlag(args[1:]) {
				serveHelp()
				return
			}
			serve(*cfgPath)
			return
		case "setup":
			if hasHelpFlag(args[1:]) {
				setupHelp()
				return
			}
			setupCmd(*cfgPath, args[1:])
			return
		case "token":
			if hasHelpFlag(args[1:]) {
				tokenHelp(args[1:])
				return
			}
			tokenCmd(*cfgPath, args[1:])
			return
		case "keys":
			if hasHelpFlag(args[1:]) {
				keysHelp(args[1:])
				return
			}
			keysCmd(*cfgPath, args[1:])
			return
		case "pair":
			if hasHelpFlag(args[1:]) {
				pairHelp(args[1:])
				return
			}
			pairCmd(*cfgPath, args[1:])
			return
		case "devices":
			devicesMain(*cfgPath, args[1:]) // exits
		case "backup":
			if hasHelpFlag(args[1:]) {
				backupHelp(args[1:])
				return
			}
			backupCmd(*cfgPath, args[1:])
			return
		case "restore":
			if hasHelpFlag(args[1:]) {
				restoreHelp()
				return
			}
			restoreCmd(*cfgPath, args[1:])
			return
		case "job":
			if hasHelpFlag(args[1:]) {
				jobHelp(args[1:])
				return
			}
			jobCmd(*cfgPath, args[1:])
			return
		case "goal":
			if hasHelpFlag(args[1:]) {
				goalHelp(args[1:])
				return
			}
			goalCmd(*cfgPath, args[1:])
			return
		default:
			if hasHelpFlag(args) {
				flag.Usage()
				os.Exit(0)
			}
			if !strings.HasPrefix(args[0], "-") {
				fmt.Fprintf(os.Stderr, "hearthd: unknown command %q\n", args[0])
				flag.Usage()
				fmt.Fprintf(os.Stderr, "\nexample: hearthd -config ./lararium.yaml token create laptop\n")
				os.Exit(2)
			}
		}
	}

	cfg, err := LoadConfig(*cfgPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	cfg.Hearth.Home = custos.ResolveHearthHome("", cfg.Hearth.Home)
	chain := cfg.Models.Default
	if *modelFlag != "" {
		chain = []string{*modelFlag}
	}

	rt, err := buildRuntime(cfg, chain)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer rt.Close()

	repl(rt)
}

// tokenCmd implements `hearthd token create|revoke|list` (spec §3).
// Create prints the plaintext exactly once, plus the ready URL whose
// fragment never reaches a proxy log.
//
//nolint:funlen,gosec // subverbs handled in-place; usage string is CLI display, not credential
func tokenCmd(cfgPath string, args []string) {
	const tokenUsage = "usage: hearthd token create <label> [--expires-in <duration>] | revoke [--by-label] <id-prefix-or-label> | list"
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, tokenUsage)
		os.Exit(2)
	}
	cfg, err := LoadConfig(cfgPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	cfg.Hearth.Home = custos.ResolveHearthHome("", cfg.Hearth.Home)
	switch args[0] {
	case "create":
		const createUsage = "usage: hearthd token create <label> [--expires-in <duration>]"
		fs := flag.NewFlagSet("create", flag.ContinueOnError)
		var expiresIn string
		fs.StringVar(&expiresIn, "expires-in", "", "duration after which the token expires")
		fs.SetOutput(io.Discard)

		var pos []string
		remaining := args[1:]
		for len(remaining) > 0 {
			if err := fs.Parse(remaining); err != nil {
				fmt.Fprintln(os.Stderr, createUsage)
				os.Exit(2)
			}
			argsLeft := fs.Args()
			if len(argsLeft) == 0 {
				break
			}
			pos = append(pos, argsLeft[0])
			remaining = argsLeft[1:]
		}

		if len(pos) != 1 {
			fmt.Fprintln(os.Stderr, createUsage)
			os.Exit(2)
		}
		label := pos[0]

		var ttl time.Duration
		if expiresIn != "" {
			d, err := time.ParseDuration(expiresIn)
			if err != nil || d <= 0 {
				fmt.Fprintf(os.Stderr, "invalid --expires-in duration %q: must be positive duration (e.g. 90m, 72h)\n", expiresIn)
				os.Exit(2)
			}
			ttl = d
		}

		store, err := surface.OpenTokenStore(filepath.Join(cfg.Hearth.Home, "tokens.json"))
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		token, err := store.CreateExpiring(label, ttl)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Println(token)
		if expiresIn != "" {
			expString := ""
			if live, err := store.List(); err == nil {
				hash := sha256.Sum256([]byte(token))
				prefix := hex.EncodeToString(hash[:])
				if len(prefix) > 8 {
					prefix = prefix[:8]
				}
				for _, item := range live {
					if item.Prefix == prefix {
						expString = item.Expires
						break
					}
				}
			}
			if expString == "" {
				expString = time.Now().UTC().Add(ttl).Format(time.RFC3339)
			}
			fmt.Printf("expires at %s\n", expString)
		}
		fmt.Printf("Open: http://%s/#%s\n", serveHostPort(cfg), token)
	case "revoke":
		const revokeUsage = "usage: hearthd token revoke [--by-label] <id-prefix-or-label>"
		fs := flag.NewFlagSet("revoke", flag.ContinueOnError)
		var byLabel bool
		fs.BoolVar(&byLabel, "by-label", false, "revoke by label instead of id prefix")
		fs.SetOutput(io.Discard)

		var pos []string
		remaining := args[1:]
		for len(remaining) > 0 {
			if err := fs.Parse(remaining); err != nil {
				fmt.Fprintln(os.Stderr, revokeUsage)
				os.Exit(2)
			}
			argsLeft := fs.Args()
			if len(argsLeft) == 0 {
				break
			}
			pos = append(pos, argsLeft[0])
			remaining = argsLeft[1:]
		}

		if len(pos) != 1 {
			fmt.Fprintln(os.Stderr, revokeUsage)
			os.Exit(2)
		}
		target := pos[0]

		store, err := surface.OpenTokenStore(filepath.Join(cfg.Hearth.Home, "tokens.json"))
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}

		if err := revokeToken(store, byLabel, target); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	case "list":
		// L-7: nothing may stay live invisibly. Display-only view —
		// hash prefixes, never plaintext.
		store, err := surface.OpenTokenStore(filepath.Join(cfg.Hearth.Home, "tokens.json"))
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		live, err := store.List()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		if len(live) == 0 {
			fmt.Println("(no API tokens are live)")
			return
		}
		labelCounts := make(map[string]int, len(live))
		hasDupes := false
		for _, t := range live {
			labelCounts[t.Label]++
			if labelCounts[t.Label] > 1 {
				hasDupes = true
			}
			expStr := "never"
			if t.Expires != "" {
				expStr = t.Expires
			}
			line := fmt.Sprintf("%-24s %s…  created %s  expires %s", t.Label, t.Prefix, t.Created, expStr)
			if t.DeviceID != "" {
				line += "  device " + t.DeviceID
			}
			if t.Expired {
				line += "  EXPIRED"
			}
			fmt.Println(line)
		}
		if hasDupes {
			fmt.Fprintln(os.Stderr, "warning: duplicate tokens detected; revoke stale entries by id prefix (hearthd token revoke <prefix>)")
		}
	default:
		fmt.Fprintln(os.Stderr, tokenUsage)
		os.Exit(2)
	}
}

// serveHostPort is the host:port the ready URL points at; a wildcard or
// empty bind is reported as loopback (the operator opens this browser).
// The port always comes from the config, never a hardcoded default.
func serveHostPort(cfg *Config) string {
	host, port, err := net.SplitHostPort(cfg.Serve.Listen)
	if err != nil {
		host, port = cfg.Serve.Listen, "7717"
	}
	if host == "" || host == "0.0.0.0" || host == "::" || host == "[::]" {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port)
}

func serve(cfgPath string) {
	cfg, err := LoadConfig(cfgPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	cfg.Hearth.Home = custos.ResolveHearthHome("", cfg.Hearth.Home)
	// Fill spec defaults (port, approval/turn timeouts) BEFORE anything
	// reads cfg.Serve: a zero timeout would arm already-expired contexts.
	if err := cfg.Serve.Normalize(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	home := cfg.Hearth.Home
	if err := loop.ValidatePersona(home); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if err := backup.RecoverSwap(home); err != nil {
		fmt.Fprintf(os.Stderr, "swap recovery failed: %v\n", err)
		os.Exit(1)
	}

	tokensPath := filepath.Join(home, "tokens.json")
	store, err := surface.OpenTokenStore(tokensPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	// Build router (shared plumbing with the REPL — audit 5.3/5.7:
	// one K2 resolver, one provider builder, provider id = config name).
	kp, err := newKeyPlumbing(cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	byName := kp.BuildProviders(cfg)
	keyReg := kp.Registry
	kstore := kp.Store
	reloadKeys := kp.Reload

	targets := func(refs []string) ([]router.Target, error) {
		var ts []router.Target
		for _, ref := range refs {
			prov, ok := byName[providerOf(ref)]
			if !ok {
				return nil, fmt.Errorf("unknown provider in ref %q", ref)
			}
			ts = append(ts, router.Target{Provider: prov, Model: modelOf(ref)})
		}
		return ts, nil
	}

	def, err := targets(cfg.Models.Default)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	rt := router.NewRouter(router.Profile{Chain: def})
	if len(cfg.Models.Compact) > 0 {
		ct, err := targets(cfg.Models.Compact)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		rt.SetProfile("compact", router.Profile{Chain: ct})
	} else {
		rt.SetProfile("compact", router.Profile{Chain: def})
	}

	sched := mustScheduler(home)

	// Build tools. The sign-in manager is owned by the surface Server created
	// below; the provider closure is late-bound so session_login and the
	// /signin/ routes share the one instance (one window, one wallet cache).
	var signinSrv *surface.Server
	tools := buildTools(home, sched, cfg.Web, func() *internalweb.SigninManager {
		if signinSrv == nil {
			return nil
		}
		return signinSrv.SigninManager()
	})

	// System prompt (validated by Hub per-session)
	requireSystemPrompt(home)

	// ApprovalHub and Hub. The approval window is the amendment v19
	// precedence chain: persisted runtime value (settings.json) > YAML
	// serve.approval_timeout > 5-minute default.
	settingsStore, ap := settingsAndApprovalHub(home, cfg.Serve)
	hub := surface.NewHub(cfg.Serve, home, cfg.Hearth.MaxTokens, cfg.Hearth.CompactionTriggerPct, tools, rt, ap)
	hub.AttachKeys(keyReg)
	hub.MaxToolCalls = cfg.Hearth.MaxToolCallsPerTurn

	attachWakes(hub, sched)

	sessions := surface.NewPenatusSource(home, hub)

	srv := &surface.Server{
		Cfg:               cfg.Serve,
		Store:             store,
		Sessions:          sessions,
		Hub:               hub,
		PairStore:         newPairStoreAdapter(openPairStore(home)),
		Enroll:            openEnrollStore(home),
		DeviceAutoApprove: cfg.Devices.IsAutoApprove(),
		HearthName:        cfg.Hearth.Name,
		Settings:          settingsStore,
		// Amendment v19: accepted approval-window changes append their
		// approval_timeout_changed row to the custody audit ledger.
		ApprovalWindowAudit: newApprovalWindowAuditHook(home),
	}
	stopModelCat := wireModelCatalogAndProfile(srv, home, cfg, kp, rt, byName)
	// Issue #128: turn-approval cards (web chat + MCP rail) become visible
	// and resolvable through the custody card surface.
	signinSrv = srv
	srv.SetApprovalHub(ap)
	srv.AttachKeys(&surface.KeysDeps{
		Store:     kstore,
		Registry:  keyReg,
		Providers: kp.ProviderInfos,
		Reload:    reloadKeys,
	})
	attachBackup(srv, cfg, home, cfgPath, hub)

	fastiAnnouncer, stopFasti := mustWireFasti(context.Background(), cfg.Fasti, home, srv, hub)

	// Control socket (KEYS-SPEC K6): CLI writes, then pings here.
	sock, err := srv.ServeSocket(filepath.Join(home, "hearthd.sock"), reloadKeys)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		if stopFasti != nil {
			stopFasti()
		}
		os.Exit(1)
	}

	bridge, stopNuntius, err := startNuntius(context.Background(), cfg, home, hub, sessions, ap)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		if stopFasti != nil {
			stopFasti()
		}
		sock.Close()
		os.Exit(1)
	}
	fastiAnnouncer.Set(bridge)
	// Custody door client: nil stop (and nothing started) unless both
	// custos.doors_sock and custos.door_token are set.
	stopDoor := startCustosAndDevices(context.Background(), cfg.Custos, home, bridge, srv, hub)
	stopBridge := func() {
		stopModelCat()
		sched.Stop()
		if stopFasti != nil {
			stopFasti()
		}
		if stopDoor != nil {
			stopDoor()
		}
		if stopNuntius != nil {
			stopNuntius()
		}
	}
	srv.OnShutdown = stopBridge

	fmt.Printf("hearthd serve: web chat + API on http://%s\n", serveHostPort(cfg))
	fmt.Printf("  open a door:  hearthd token create <label>   (prints a ready URL, shown once)\n")

	if err := srv.ListenAndServe(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		sock.Close()
		stopBridge()
		os.Exit(1)
	}
	sock.Close()
	stopBridge()
}

// newApprovalWindowAuditHook wires the amendment v19 custody audit row
// (approval_timeout_changed) for accepted approval-window changes. It
// follows the profile_configured precedent: hearthd appends directly to
// its custody audit ledger — the same flock-serialized, tail-chained
// writer the device rails kinds use — so no new cross-binary wire is
// introduced. actor stays "surface"; via/device fields carry the v18
// credential-binding attribution the surface derived server-side.
func newApprovalWindowAuditHook(home string) func(oldWindow, newWindow time.Duration, via string, attr surface.CustosAttribution) {
	al := custos.NewAuditLogger(filepath.Join(home, "custos"))
	return func(oldWindow, newWindow time.Duration, via string, attr surface.CustosAttribution) {
		_ = al.Append(custos.AuditRecord{
			Kind:        surface.AuditKindApprovalTimeoutChanged,
			Actor:       "surface",
			Via:         via,
			DeviceID:    attr.DeviceID,
			DisplayName: attr.DisplayName,
			Reason:      fmt.Sprintf("%ds->%ds", int(oldWindow/time.Second), int(newWindow/time.Second)),
		})
	}
}

// settingsAndApprovalHub opens the persisted runtime-settings overlay in
// the hearth home and builds the ApprovalHub seeded by the amendment v19
// precedence chain (persisted > YAML serve.approval_timeout > default).
func settingsAndApprovalHub(home string, serveCfg surface.ServeConfig) (*surface.SettingsStore, *surface.ApprovalHub) {
	settings := surface.OpenSettingsStore(filepath.Join(home, "settings.json"))
	return settings, surface.NewApprovalHub(surface.EffectiveApprovalTimeout(settings, serveCfg))
}

func newProfileAuditHook(home string) func(actor string, changes []surface.ProfileAuditChange) {
	auditDir := filepath.Join(home, "custos")
	al := custos.NewAuditLogger(auditDir)
	return func(actor string, changes []surface.ProfileAuditChange) {
		if len(changes) == 0 {
			return
		}
		names := make([]string, 0, len(changes))
		deltas := make([]string, 0, len(changes))
		for _, ch := range changes {
			names = append(names, ch.Field)
			deltas = append(deltas, fmt.Sprintf("%s:%d->%d", ch.Field, ch.OldBytes, ch.NewBytes))
		}
		_ = al.Append(custos.AuditRecord{
			Kind:   "profile_configured",
			Actor:  actor,
			Via:    "web",
			Names:  names,
			Reason: strings.Join(deltas, ","),
		})
	}
}

func attachBackup(srv *surface.Server, cfg *Config, home, cfgPath string, hub *surface.Hub) {
	srv.BackupCheck = func() error {
		if len(cfg.Backup.EncryptTo) == 0 {
			return errors.New("no recipients configured")
		}
		return nil
	}
	srv.Backup = func(outAbs string, noConfig bool, progress func(string)) error {
		if len(cfg.Backup.EncryptTo) == 0 {
			return errors.New("no recipients configured")
		}
		recipients, err := backup.ParseRecipients(cfg.Backup.EncryptTo)
		if err != nil {
			return fmt.Errorf("invalid recipient in backup.encrypt_to: %w", err)
		}
		return backup.CreateFromDaemon(home, cfgPath, outAbs, noConfig, hub.SingleWriterLock, progress, recipients...)
	}
}

func hasHelpFlag(args []string) bool {
	for _, a := range args {
		if a == "-h" || a == "--help" || a == "-help" {
			return true
		}
	}
	return false
}

func hasSubverb(args []string, verb string) bool {
	for _, a := range args {
		if a == verb {
			return true
		}
	}
	return false
}

// isHexTarget reports whether target is made only of hex digits (any
// case, any length > 0), i.e. shaped like a stored-hash revoke handle
// rather than a label. Length and uniqueness are the store's business;
// its "at least 8 hex" message educates short prefixes.
func isHexTarget(target string) bool {
	if target == "" {
		return false
	}
	for _, c := range []byte(target) {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}

// revokeToken resolves one revoke target: --by-label forces the label
// path; otherwise hex-shaped targets are stored-hash prefixes and
// anything else is a label (the V5b spec contract `token revoke
// <label>` stays label-first). A label that looks like hex needs
// --by-label — same rule as before, ambiguity never guesses.
func revokeToken(store *surface.TokenStore, byLabel bool, target string) error {
	if !byLabel && isHexTarget(target) {
		n, err := store.RevokeHashPrefix(target)
		if err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("no token with prefix %q", target)
		}
		fmt.Printf("revoked %q (effective on the daemon's next request)\n", target)
		return nil
	}
	n, err := store.RevokeLabel(target)
	if err != nil {
		return err
	}
	if n == 0 {
		if byLabel {
			return fmt.Errorf("no token with label %q", target)
		}
		return fmt.Errorf("no token with prefix or label %q", target)
	}
	fmt.Printf("revoked %d token(s) labeled %q (effective on the daemon's next request)\n", n, target)
	return nil
}

func tokenHelp(args []string) {
	if hasSubverb(args, "create") {
		fmt.Fprintln(os.Stderr, "usage: hearthd token create <label> [--expires-in <duration>]")
		os.Exit(0)
	}
	if hasSubverb(args, "revoke") {
		fmt.Fprintln(os.Stderr, "usage: hearthd token revoke [--by-label] <id-prefix-or-label>")
		os.Exit(0)
	}
	if hasSubverb(args, "list") {
		fmt.Fprintln(os.Stderr, "usage: hearthd token list")
		os.Exit(0)
	}
	fmt.Fprintln(os.Stderr, "usage: hearthd token create <label> [--expires-in <duration>] | revoke [--by-label] <id-prefix-or-label> | list")
	os.Exit(0)
}

func keysHelp(args []string) {
	if hasSubverb(args, "set") {
		fmt.Fprintln(os.Stderr, "usage: hearthd keys set <provider>")
		os.Exit(0)
	}
	if hasSubverb(args, "rm") {
		fmt.Fprintln(os.Stderr, "usage: hearthd keys rm <provider>")
		os.Exit(0)
	}
	if hasSubverb(args, "list") {
		fmt.Fprintln(os.Stderr, "usage: hearthd keys list")
		os.Exit(0)
	}
	fmt.Fprintln(os.Stderr, "usage: hearthd keys list|set <provider>|rm <provider>")
	os.Exit(0)
}

func pairHelp(args []string) {
	if hasSubverb(args, "create") {
		fmt.Fprintln(os.Stderr, "usage: hearthd pair create [--device] [--stdout]")
		os.Exit(0)
	}
	if hasSubverb(args, "revoke") {
		fmt.Fprintln(os.Stderr, "usage: hearthd pair revoke --all")
		os.Exit(0)
	}
	if hasSubverb(args, "status") {
		fmt.Fprintln(os.Stderr, "usage: hearthd pair status")
		os.Exit(0)
	}
	if hasSubverb(args, "unpair") {
		fmt.Fprintln(os.Stderr, "usage: hearthd pair unpair <user_id>")
		os.Exit(0)
	}
	fmt.Fprintln(os.Stderr, pairUsage)
	os.Exit(0)
}

func backupHelp(args []string) {
	if hasSubverb(args, "create") {
		fmt.Fprintf(os.Stderr, "usage: hearthd backup create [--out <path>] [--no-config] [--to <age1...>] [--passphrase] [--plaintext]\n\n%s\n", backup.SecretsHonestyLine)
		os.Exit(0)
	}
	if hasSubverb(args, "list") {
		fmt.Fprintf(os.Stderr, "usage: hearthd backup list <file> [--identity <file>]\n")
		os.Exit(0)
	}
	if hasSubverb(args, "verify") {
		fmt.Fprintf(os.Stderr, "usage: hearthd backup verify <file> [--identity <file>]\n")
		os.Exit(0)
	}
	if hasSubverb(args, "extract-config") {
		fmt.Fprintf(os.Stderr, "usage: hearthd backup extract-config <file> <path> [--identity <file>]\n")
		os.Exit(0)
	}
	if hasSubverb(args, "keygen") {
		fmt.Fprintf(os.Stderr, "usage: hearthd backup keygen [--out <identity-file>]\n")
		os.Exit(0)
	}
	printBackupUsage()
	os.Exit(0)
}

func restoreHelp() {
	printRestoreUsage()
	os.Exit(0)
}

func jobHelp(args []string) {
	if hasSubverb(args, "add") {
		fmt.Fprintln(os.Stderr, "usage: hearthd job add [--name <name>] (--every <dur> | --schedule <json>) [--prompt <text>] [--channel <dest>]")
		os.Exit(0)
	}
	if hasSubverb(args, "list") {
		fmt.Fprintln(os.Stderr, "usage: hearthd job list [--json]")
		os.Exit(0)
	}
	if hasSubverb(args, "pause") {
		fmt.Fprintln(os.Stderr, "usage: hearthd job pause <id>")
		os.Exit(0)
	}
	if hasSubverb(args, "resume") {
		fmt.Fprintln(os.Stderr, "usage: hearthd job resume <id>")
		os.Exit(0)
	}
	if hasSubverb(args, "remove") {
		fmt.Fprintln(os.Stderr, "usage: hearthd job remove <id>")
		os.Exit(0)
	}
	if hasSubverb(args, "run") {
		fmt.Fprintln(os.Stderr, "usage: hearthd job run <id>")
		os.Exit(0)
	}
	if hasSubverb(args, "edit") {
		fmt.Fprintln(os.Stderr, "usage: hearthd job edit <id> [--name <name>] [--every <dur> | --schedule <json>] [--prompt <text>] [--enabled]")
		os.Exit(0)
	}
	printJobUsage()
	os.Exit(0)
}

func goalHelp(args []string) {
	if hasSubverb(args, "new") {
		fmt.Fprintln(os.Stderr, "usage: hearthd goal new [<title>] --objective <req> [--turns <n>] [--session <s>] [--step-after <dur>]")
		os.Exit(0)
	}
	if hasSubverb(args, "list") {
		fmt.Fprintln(os.Stderr, "usage: hearthd goal list [--json]")
		os.Exit(0)
	}
	if hasSubverb(args, "pause") {
		fmt.Fprintln(os.Stderr, "usage: hearthd goal pause <id>")
		os.Exit(0)
	}
	if hasSubverb(args, "resume") {
		fmt.Fprintln(os.Stderr, "usage: hearthd goal resume <id>")
		os.Exit(0)
	}
	if hasSubverb(args, "cancel") {
		fmt.Fprintln(os.Stderr, "usage: hearthd goal cancel <id>")
		os.Exit(0)
	}
	if hasSubverb(args, "close") {
		fmt.Fprintln(os.Stderr, "usage: hearthd goal close <id>")
		os.Exit(0)
	}
	printGoalUsage()
	os.Exit(0)
}

func setupHelp() {
	fmt.Fprintf(os.Stderr, "Usage: hearthd setup [--config <path>] [--defaults]\n\nInteractive AI provider and model setup wizard.\n")
	os.Exit(0)
}

// mustScheduler creates the wake scheduler rooted at the hearth home, or
// exits: serve cannot honor scheduled wakes without a persistence root.
func mustScheduler(home string) *loop.Scheduler {
	sched, err := loop.NewScheduler(home, nil)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	return sched
}

// attachWakes routes due wakes through headless turns and starts the clock.
func attachWakes(hub *surface.Hub, sched *loop.Scheduler) {
	sched.SetTurnFunc(func(ctx context.Context, sessionID, prompt string) error {
		return hub.RunHeadlessTurn(ctx, sessionID, prompt, "heartbeat", 0, nil)
	})
	sched.Start(context.Background())
}

// requireSystemPrompt validates the persona files at boot and logs any
// injection-budget warnings; exits when the persona is unusable.
func requireSystemPrompt(home string) {
	_, warnings, err := loop.SystemPrompt(home)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	logServeWarnings(warnings)
}

// logServeWarnings prints config/system-prompt warnings, then warns when
// the embedded web bundle carries no JS assets (a stub dist), so a source
// checkout without `npm run build` says so at boot instead of serving a
// blank chat UI.
func logServeWarnings(warnings []string) {
	for _, w := range warnings {
		fmt.Fprintln(os.Stderr, "⚠ "+w)
	}
	if surface.IsStubWebFS(web.FS) {
		fmt.Fprintln(os.Stderr, "warning: web assets not built — run (cd web && npm ci && npm run build) and rebuild, or use the official Docker image; the chat UI will not load")
	}
}

func serveHelp() {
	fmt.Fprintf(os.Stderr, "Usage: hearthd serve [--config <path>] [--model <model>]\n")
	os.Exit(0)
}

// openPairStore opens the nuntius pairing store for the surface
// (issue #184). A pairing store that cannot open is a fatal serve-time
// fault, same policy as the token store next door.
func openPairStore(home string) *nuntius.PairStore {
	ps, err := nuntius.NewPairStore(filepath.Join(home, "nuntius"))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	return ps
}

// openEnrollStore opens the per-device enrollment code store for the surface
// (DEVICE-RAILS-SPEC D-ENROLL). Same fatal serve-time fault policy as openPairStore.
func openEnrollStore(home string) *devices.EnrollStore {
	es, err := devices.NewEnrollStore(filepath.Join(home, "custos"), nil)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	return es
}
