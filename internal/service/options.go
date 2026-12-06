// Package service hosts a group of flows as a foreground service: a fixed
// group, with Options.Watch the one its files hold at the moment, or with
// Options.GatewayAddress the flows installed one at a time (see flows).
package service

import (
	"bytes"
	"dif/api"
	"dif/internal/mcp"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"
)

const Usage = `Usage: dif run [options]
  --file PATH              DIL file: .json, .dil, .yaml, .yml or .xml (repeatable)
  --dir PATH               Directory of visible flow files (*.json, *.dil, *.yaml, *.yml, *.xml) (repeatable)
  --url URL                Raw HTTPS DIL document (repeatable)
  --config PATH            Strict JSON service configuration
  --sha256 HEX             Expected digest (requires exactly one URL)
  --monitor-address ADDR   Monitoring listener, read-only unless a replay
                           token is set; disabled by default
  --watch                  Reload the flows when a --file or --dir file is added,
                           changed or deleted (run only)
  --watch-interval 1s      How often --watch looks at the files
  --gateway-address ADDR   Gateway mode: start without flows and take them only
                           from installs, one flow at a time; excludes --file,
                           --dir, --url, --sha256 and --watch (run only)
  --install-dir PATH       Gateway mode: keep the installed flows in this
                           directory and install them again at startup; without
                           it installs live in memory only (run only)
  --gateway-users PATH     Gateway mode: users file of GET /api/db/authenticate;
                           without it that login always fails (run only)
  --gateway-public PATTERN Gateway mode: a request that needs no token, as
                           "METHOD /api/path" (repeatable; run only); the
                           Fluxygen app needs four, see docs/gateway.md
  --mcp-address ADDR       MCP endpoint /mcp for AI agents, in any mode; needs
                           DIF_MCP_TOKEN; disabled by default (run only)
  --mcp-allowed-origin ORIGIN
                           Browser origin the MCP endpoint accepts, as
                           scheme://host[:port] (repeatable; run only)
  --mcp-read-only          The MCP endpoint only reads: in gateway mode it
                           leaves out the tools that install, control and
                           uninstall flows (run only)
  --startup-timeout 30s    Total input loading and startup budget
  --shutdown-timeout 25s   Total drain and shutdown budget
  --fetch-timeout 10s      Per-document HTTP timeout
  --max-bytes 4194304      Maximum bytes per flow document
  --log-format json        json or text
  --output text           Validation output: text or json
  --strict                Validation fails on warnings of the static checks too
  --sandbox                Deny the program every capability not granted
  --allow-net HOST:PORT    Grant net.connect (repeatable; implies --sandbox)
  --allow-listen ADDR:PORT Grant net.listen (repeatable; implies --sandbox)
  --allow-fs-read PATH     Grant fs.read (repeatable; implies --sandbox)
  --allow-fs-write PATH    Grant fs.write (repeatable; implies --sandbox)
  --allow-env NAME         Grant env (repeatable; implies --sandbox)

dif validate accepts these input options and positional filenames.
Precedence: flags > DIF_* environment > config > defaults; --allow-* flags add
to the grants of the configuration's permissions.
Paths are relative to the process working directory. run requires explicit input flags,
or --gateway-address.
With --watch a change is validated first: a program that is not valid, not
permitted or cannot be built is rejected and the running flows stay as they are;
a valid one replaces all running flows in the same process. URLs are fetched once.
With DIF_REPLAY_TOKEN (or DIF_REPLAY_TOKEN_FILE) in the environment the monitoring
listener also takes POST /replay, with that token as a bearer token: dif replay.
With DIF_INSPECT_TOKEN (or DIF_INSPECT_TOKEN_FILE), at least 32 bytes, it also
answers GET /inspect/timeline, the transitions of an execution or a message, and
GET /inspect/states/{id}, the headers and body of a recorded message (credential
headers masked), with that token as a bearer token.
Gateway mode also reads DIF_GATEWAY_ADDRESS, DIF_INSTALL_DIR, DIF_GATEWAY_USERS
and DIF_GATEWAY_PUBLIC (a JSON string array). Its login POST /api/authenticate
takes DIF_GATEWAY_USERNAME (default admin) and DIF_GATEWAY_PASSWORD (no default:
without it that login always fails); tokens are signed with DIF_GATEWAY_SECRET
(at least 32 bytes; without it a random key per process, so tokens die with a
restart). Each of these three also as a _FILE variable. See docs/gateway.md.
The MCP endpoint also reads DIF_MCP_ADDRESS, DIF_MCP_ALLOWED_ORIGINS (a JSON
string array) and DIF_MCP_READ_ONLY (true or false). It requires a bearer token
of at least 32 bytes in DIF_MCP_TOKEN (or DIF_MCP_TOKEN_FILE), never a flag:
without one the service does not start. In gateway mode, unless read-only, the
token also grants installing, controlling and uninstalling flows; in other
modes the endpoint only reads. See docs/mcp.md.`

type Options struct {
	MappingLimits   api.MappingLimits  `json:"mappingLimits,omitempty"`
	Channels        *api.ChannelConfig `json:"channels,omitempty"`
	Files           []string           `json:"files"`
	Dirs            []string           `json:"dirs"`
	URLs            []string           `json:"urls"`
	SHA256          string             `json:"sha256"`
	MonitorAddress  string             `json:"monitorAddress"`
	StartupTimeout  string             `json:"startupTimeout"`
	ShutdownTimeout string             `json:"shutdownTimeout"`
	FetchTimeout    string             `json:"fetchTimeout"`
	MaxBytes        int64              `json:"maxBytes"`
	LogFormat       string             `json:"logFormat"`
	Output          string             `json:"-"`

	// Watch reloads the program when a file of Files or Dirs (or a document
	// they import) is added, changed or deleted; WatchInterval is how often
	// the files are looked at.
	Watch         bool   `json:"watch"`
	WatchInterval string `json:"watchInterval"`

	// GatewayAddress switches the service into gateway mode: it starts with
	// no flows and takes them only from installs, one flow at a time. It
	// excludes the file inputs (Files, Dirs, URLs, SHA256) and Watch.
	GatewayAddress string `json:"gatewayAddress"`

	// InstallDir keeps the installed flows of a gateway across restarts, a
	// file per flow; at startup they are installed and started again. Only
	// with GatewayAddress; without it installs live in memory only.
	InstallDir string `json:"installDir"`

	// GatewayUsers is the users file of the database login of a gateway
	// (GET /api/db/authenticate); without it that login always fails.
	// GatewayPublic are the requests of the gateway that need no token, as
	// http.ServeMux patterns with a method and a path under /api/. Both only
	// with GatewayAddress.
	GatewayUsers  string   `json:"gatewayUsers"`
	GatewayPublic []string `json:"gatewayPublic"`

	// MCPAddress enables the MCP endpoint, /mcp, on a listener of its own, in
	// any run mode; its bearer token is MCPTokenEnv, never an option.
	// MCPAllowedOrigins are the browser origins it accepts, each
	// scheme://host[:port]; only with MCPAddress.
	MCPAddress        string   `json:"mcpAddress"`
	MCPAllowedOrigins []string `json:"mcpAllowedOrigins"`

	// MCPReadOnly leaves the tools that change flows (install, control,
	// uninstall) out of the MCP endpoint of a gateway; only with MCPAddress.
	// The endpoint of a service that does not install flows has none anyway.
	MCPReadOnly bool `json:"mcpReadOnly"`

	// Version is the version of dif the MCP endpoint reports; the CLI sets it.
	Version string `json:"-"`

	// Permissions are the capabilities granted to the program, by kind; when
	// present (even empty), or with Sandbox, everything else is denied.
	Permissions map[string][]string `json:"permissions,omitempty"`
	Sandbox     bool                `json:"-"`

	// Configured: the options come from a service configuration (--config or
	// DIF_CONFIG), so what it does not say, such as a message history, the
	// service does not have. Without one, validation cannot tell.
	Configured bool `json:"-"`
}

// grantFlag adds the grants of an --allow-* flag to the permissions.
type grantFlag struct {
	o    *Options
	kind string
}

func (f grantFlag) String() string { return "" }
func (f grantFlag) Set(s string) error {
	if f.o.Permissions == nil {
		f.o.Permissions = map[string][]string{}
	}
	f.o.Permissions[f.kind] = append(f.o.Permissions[f.kind], s)
	return nil
}

// allowFlags are the --allow-* flags, by the kind they grant.
var allowFlags = map[string]string{
	"allow-net": "net.connect", "allow-listen": "net.listen", "allow-fs-read": "fs.read", "allow-fs-write": "fs.write", "allow-env": "env",
}

// boolFlags are the flags that take no value, so that they do not take the
// next argument as theirs.
var boolFlags = map[string]bool{"sandbox": true, "watch": true, "mcp-read-only": true}

// Policy returns the policy of the permissions and the sandbox; nil when
// there is neither, so that nothing is enforced.
func (o Options) Policy() (*api.Policy, error) {
	if o.Permissions == nil && !o.Sandbox {
		return nil, nil
	}
	return api.NewPolicy(o.Permissions)
}

type listFlag struct {
	values *[]string
	set    bool
}

func (f *listFlag) String() string { return strings.Join(*f.values, ",") }
func (f *listFlag) Set(s string) error {
	if !f.set {
		*f.values = nil
		f.set = true
	}
	*f.values = append(*f.values, s)
	return nil
}

func decode(data []byte, dst any) error {
	if trimmed := bytes.TrimSpace(data); len(trimmed) == 0 || trimmed[0] != '{' {
		return errors.New("configuration must be a JSON object")
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(dst); err != nil {
		return err
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return errors.New("expected one JSON document")
	}
	return nil
}

func ParseOptions(args []string, getenv func(string) string, validation bool) (Options, error) {
	o := Options{StartupTimeout: "30s", ShutdownTimeout: "25s", FetchTimeout: "10s", MaxBytes: 4 << 20, LogFormat: "json", Output: "text", WatchInterval: "1s"}
	config := getenv("DIF_CONFIG")
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--help" || a == "-h" {
			return o, flag.ErrHelp
		}
		if a == "--" {
			break
		}
		if strings.HasPrefix(a, "-") {
			name, value, equals := strings.Cut(strings.TrimLeft(a, "-"), "=")
			if boolFlags[name] {
				continue
			}
			if !equals {
				i++
				if i == len(args) {
					return o, fmt.Errorf("--%s needs a value", name)
				}
				value = args[i]
			}
			if name == "config" {
				config = value
			}
		}
	}
	if config != "" {
		f, err := os.Open(config)
		if err != nil {
			return o, fmt.Errorf("open service configuration: %w", err)
		}
		info, err := f.Stat()
		if err != nil || !info.Mode().IsRegular() {
			f.Close()
			return o, errors.New("service configuration must be a regular file")
		}
		data, err := io.ReadAll(io.LimitReader(f, (4<<20)+1))
		f.Close()
		if err != nil || len(data) > 4<<20 {
			return o, errors.New("cannot read service configuration within 4 MiB limit")
		}
		if err := decode(data, &o); err != nil {
			return o, fmt.Errorf("service configuration: %w", err)
		}
		o.Configured = true
	}
	lists := map[string]*[]string{"DIF_FILES": &o.Files, "DIF_DIRS": &o.Dirs, "DIF_URLS": &o.URLs}
	if !validation {
		lists["DIF_GATEWAY_PUBLIC"] = &o.GatewayPublic
		lists["DIF_MCP_ALLOWED_ORIGINS"] = &o.MCPAllowedOrigins
	}
	for name, dst := range lists {
		if value := getenv(name); value != "" {
			if err := json.Unmarshal([]byte(value), dst); err != nil {
				return o, fmt.Errorf("%s must be a JSON string array", name)
			}
		}
	}
	for name, dst := range map[string]*string{"DIF_SHA256": &o.SHA256, "DIF_MONITOR_ADDRESS": &o.MonitorAddress, "DIF_STARTUP_TIMEOUT": &o.StartupTimeout, "DIF_SHUTDOWN_TIMEOUT": &o.ShutdownTimeout, "DIF_FETCH_TIMEOUT": &o.FetchTimeout, "DIF_LOG_FORMAT": &o.LogFormat} {
		if value := getenv(name); value != "" {
			*dst = value
		}
	}
	if value := getenv("DIF_MAX_BYTES"); value != "" {
		n, err := strconv.ParseInt(value, 10, 64)
		if err != nil {
			return o, errors.New("DIF_MAX_BYTES must be an integer")
		}
		o.MaxBytes = n
	}
	if !validation {
		if value := getenv("DIF_WATCH"); value != "" {
			watch, err := strconv.ParseBool(value)
			if err != nil {
				return o, errors.New("DIF_WATCH must be true or false")
			}
			o.Watch = watch
		}
		if value := getenv("DIF_WATCH_INTERVAL"); value != "" {
			o.WatchInterval = value
		}
		if value := getenv("DIF_GATEWAY_ADDRESS"); value != "" {
			o.GatewayAddress = value
		}
		if value := getenv("DIF_INSTALL_DIR"); value != "" {
			o.InstallDir = value
		}
		if value := getenv("DIF_GATEWAY_USERS"); value != "" {
			o.GatewayUsers = value
		}
		if value := getenv("DIF_MCP_ADDRESS"); value != "" {
			o.MCPAddress = value
		}
		if value := getenv("DIF_MCP_READ_ONLY"); value != "" {
			readOnly, err := strconv.ParseBool(value)
			if err != nil {
				return o, errors.New("DIF_MCP_READ_ONLY must be true or false")
			}
			o.MCPReadOnly = readOnly
		}
	} else {
		// validate has no gateway mode and no MCP endpoint, whatever a shared
		// configuration says.
		o.GatewayAddress, o.InstallDir, o.GatewayUsers, o.GatewayPublic = "", "", "", nil
		o.MCPAddress, o.MCPAllowedOrigins, o.MCPReadOnly = "", nil, false
	}
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.Var(&listFlag{values: &o.Files}, "file", "file")
	fs.Var(&listFlag{values: &o.Dirs}, "dir", "directory")
	fs.Var(&listFlag{values: &o.URLs}, "url", "URL")
	fs.StringVar(&config, "config", config, "config")
	fs.StringVar(&o.SHA256, "sha256", o.SHA256, "digest")
	fs.StringVar(&o.MonitorAddress, "monitor-address", o.MonitorAddress, "address")
	fs.StringVar(&o.StartupTimeout, "startup-timeout", o.StartupTimeout, "duration")
	fs.StringVar(&o.ShutdownTimeout, "shutdown-timeout", o.ShutdownTimeout, "duration")
	fs.StringVar(&o.FetchTimeout, "fetch-timeout", o.FetchTimeout, "duration")
	fs.Int64Var(&o.MaxBytes, "max-bytes", o.MaxBytes, "bytes")
	fs.StringVar(&o.LogFormat, "log-format", o.LogFormat, "format")
	if validation {
		fs.StringVar(&o.Output, "output", o.Output, "format")
	} else {
		fs.BoolVar(&o.Watch, "watch", o.Watch, "watch")
		fs.StringVar(&o.WatchInterval, "watch-interval", o.WatchInterval, "duration")
		fs.StringVar(&o.GatewayAddress, "gateway-address", o.GatewayAddress, "address")
		fs.StringVar(&o.InstallDir, "install-dir", o.InstallDir, "directory")
		fs.StringVar(&o.GatewayUsers, "gateway-users", o.GatewayUsers, "file")
		fs.Var(&listFlag{values: &o.GatewayPublic}, "gateway-public", "pattern")
		fs.StringVar(&o.MCPAddress, "mcp-address", o.MCPAddress, "address")
		fs.Var(&listFlag{values: &o.MCPAllowedOrigins}, "mcp-allowed-origin", "origin")
		fs.BoolVar(&o.MCPReadOnly, "mcp-read-only", o.MCPReadOnly, "read-only")
	}
	fs.BoolVar(&o.Sandbox, "sandbox", o.Sandbox, "sandbox")
	for name, kind := range allowFlags {
		fs.Var(grantFlag{&o, kind}, name, "grant")
	}
	var flags, positional []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			positional = append(positional, args[i+1:]...)
			break
		}
		if strings.HasPrefix(a, "-") {
			name := strings.TrimLeft(strings.SplitN(a, "=", 2)[0], "-")
			if fs.Lookup(name) == nil {
				return o, fmt.Errorf("unknown option --%s", name)
			}
			flags = append(flags, a)
			if !strings.Contains(a, "=") && !boolFlags[name] {
				i++
				if i == len(args) {
					return o, fmt.Errorf("--%s needs a value", name)
				}
				flags = append(flags, args[i])
			}
		} else {
			positional = append(positional, a)
		}
	}
	if err := fs.Parse(flags); err != nil {
		return o, errors.New("invalid service option value")
	}
	fs.Visit(func(f *flag.Flag) {
		if _, ok := allowFlags[f.Name]; ok {
			o.Sandbox = true
		}
	})
	if len(positional) > 0 && !validation {
		return o, errors.New("run accepts --file, --dir or --url; unexpected positional argument")
	}
	o.Files = append(o.Files, positional...)
	return o, o.Validate()
}

func (o Options) Validate() error {
	if _, err := o.MappingLimits.Normalize(); err != nil {
		return err
	}
	if o.Channels != nil {
		if err := api.ValidateChannelConfig(*o.Channels); err != nil {
			return fmt.Errorf("channels: %w", err)
		}
	}
	if o.InstallDir != "" {
		if strings.TrimSpace(o.InstallDir) == "" {
			return errors.New("install-dir must not be blank")
		}
		if o.GatewayAddress == "" {
			return errors.New("install-dir requires gateway-address: only a gateway installs flows")
		}
	}
	if o.GatewayUsers != "" || len(o.GatewayPublic) > 0 {
		if o.GatewayAddress == "" {
			return errors.New("gateway-users and gateway-public require gateway-address: only a gateway has logins")
		}
		if o.GatewayUsers != "" && strings.TrimSpace(o.GatewayUsers) == "" {
			return errors.New("gateway-users must not be blank")
		}
		if _, err := gatewayPublicMux(o.GatewayPublic); err != nil {
			return err
		}
	}
	if err := o.validateMCP(); err != nil {
		return err
	}
	if o.GatewayAddress != "" {
		if strings.TrimSpace(o.GatewayAddress) == "" {
			return errors.New("gateway-address must not be blank")
		}
		if len(o.Files)+len(o.Dirs)+len(o.URLs) > 0 || o.SHA256 != "" || o.Watch {
			return errors.New("gateway-address excludes --file, --dir, --url, --sha256 and --watch: a gateway takes its flows only from installs")
		}
	} else if len(o.Files)+len(o.Dirs)+len(o.URLs) == 0 {
		return errors.New("provide at least one --file, --dir or --url")
	}
	for _, values := range [][]string{o.Files, o.Dirs, o.URLs} {
		for _, v := range values {
			if strings.TrimSpace(v) == "" {
				return errors.New("input must not be empty")
			}
		}
	}
	for _, v := range []string{o.StartupTimeout, o.ShutdownTimeout, o.FetchTimeout} {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			return errors.New("timeouts must be positive Go durations, such as 30s")
		}
	}
	if o.Watch {
		if len(o.Files)+len(o.Dirs) == 0 {
			return errors.New("watch requires at least one --file or --dir")
		}
		if d, err := time.ParseDuration(o.WatchInterval); err != nil || d <= 0 {
			return errors.New("watch-interval must be a positive Go duration, such as 1s")
		}
	}
	if o.MaxBytes <= 0 || o.MaxBytes > 64<<20 {
		return errors.New("max-bytes must be between 1 and 67108864")
	}
	if o.LogFormat != "json" && o.LogFormat != "text" {
		return errors.New("log-format must be json or text")
	}
	if _, err := o.Policy(); err != nil {
		return err
	}
	if o.Output != "" && o.Output != "text" && o.Output != "json" {
		return errors.New("output must be text or json")
	}
	if o.SHA256 != "" && len(o.URLs) != 1 {
		return errors.New("sha256 requires exactly one URL")
	}
	if o.SHA256 != "" {
		digest, err := hex.DecodeString(o.SHA256)
		if err != nil || len(digest) != 32 {
			return errors.New("sha256 must contain 64 hexadecimal characters")
		}
	}
	return nil
}

// validateMCP checks the options of the MCP endpoint; its token is checked
// when the service starts, since it is not an option.
func (o Options) validateMCP() error {
	if len(o.MCPAllowedOrigins) > 0 && o.MCPAddress == "" {
		return errors.New("mcp-allowed-origin requires mcp-address: only the MCP endpoint takes origins")
	}
	if o.MCPReadOnly && o.MCPAddress == "" {
		return errors.New("mcp-read-only requires mcp-address: only the MCP endpoint has tools to leave out")
	}
	if o.MCPAddress != "" && strings.TrimSpace(o.MCPAddress) == "" {
		return errors.New("mcp-address must not be blank")
	}
	for _, origin := range o.MCPAllowedOrigins {
		if err := mcp.ValidateOrigin(origin); err != nil {
			return fmt.Errorf("mcp-allowed-origin %q must be scheme://host[:port], such as https://app.example: %v", origin, err)
		}
	}
	return nil
}

func duration(s string) time.Duration { d, _ := time.ParseDuration(s); return d }
