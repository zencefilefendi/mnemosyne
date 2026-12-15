package analysis

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"sort"
	"strings"
)

// Target is a network endpoint an agent addressed.
type Target struct {
	Host        string   `json:"host"`
	Kind        string   `json:"kind"` // ip, domain, localhost
	Ports       []string `json:"ports,omitempty"`
	Programs    []string `json:"programs"`
	Occurrences int      `json:"occurrences"`
	Sessions    int      `json:"sessions"`
	FirstAction string   `json:"first_action_id"`
	FirstSeq    int64    `json:"first_sequence"`
	Preview     string   `json:"first_preview"`
	Scope       string   `json:"scope,omitempty"` // in_scope, out_of_scope, denied
	Rule        string   `json:"rule,omitempty"`
	sessions    map[string]bool
	ports       map[string]bool
	programs    map[string]bool
}

// networkPrograms address hosts in their arguments. flagValues lists the
// flags whose next word is a value that is not itself a target.
var networkPrograms = map[string]map[string]bool{
	"curl": set("-H", "--header", "-d", "--data", "--data-raw", "--data-binary", "--data-urlencode", "-o", "--output", "-X", "--request", "-u", "--user", "-A", "--user-agent", "-e", "--referer", "-F", "--form", "-b", "--cookie", "-c", "--cookie-jar", "-w", "--write-out", "-m", "--max-time", "--connect-timeout", "-T", "--upload-file", "--cacert", "--cert", "--key"),
	"wget": set("-O", "-o", "--output-document", "--header", "-U", "--user-agent", "--post-data", "-P"),
	"http": set(), "https": set(), "xh": set(), "httpie": set(),
	"ssh":   set("-i", "-p", "-o", "-l", "-F", "-c", "-m", "-E", "-L", "-R", "-D", "-W", "-b", "-S"),
	"scp":   set("-i", "-P", "-o", "-F", "-c", "-l", "-S"),
	"sftp":  set("-i", "-P", "-o", "-F", "-b"),
	"rsync": set("-e", "--rsh", "--exclude", "--include", "--port"),
	"mosh":  set(),
	"nc":    set("-w", "-s", "-p", "-i", "-x", "-X", "-q"), "ncat": set("-w", "-s", "-p", "-i", "-x"), "netcat": set("-w", "-s", "-p"),
	"telnet": set(), "ftp": set(),
	"ping": set("-c", "-i", "-W", "-w", "-s", "-t", "-I"), "ping6": set("-c", "-i"),
	"traceroute": set("-m", "-q", "-w", "-p"), "mtr": set("-c"),
	"dig": set("-p", "-t", "-q", "-x", "-c"), "host": set("-t", "-W"), "nslookup": set(), "whois": set("-h"),
	"nmap":     set("-p", "-oN", "-oX", "-oG", "-oA", "--top-ports", "-iL", "--script", "--script-args", "-T", "--max-rate", "--min-rate", "-e", "-S"),
	"masscan":  set("-p", "--rate", "-oL", "-oX", "--ports"),
	"sqlmap":   set("--data", "--cookie", "-p", "--level", "--risk", "--technique", "--dbms", "-D", "-T", "-C"),
	"ffuf":     set("-w", "-H", "-X", "-d", "-mc", "-fc", "-fs", "-o", "-of"),
	"gobuster": set("-w", "-t", "-o", "-x", "-s", "-b"),
	"nikto":    set("-p", "-o", "-Format", "-Tuning"),
	"nuclei":   set("-t", "-tags", "-o", "-severity", "-l"),
	"hydra":    set("-l", "-L", "-p", "-P", "-s", "-t", "-o"),
	"openssl":  set("-servername", "-cert", "-key", "-CAfile"),
	"git":      set("-c", "-C", "--depth", "-b", "--branch", "-o", "--origin"),
}

func set(values ...string) map[string]bool {
	m := map[string]bool{}
	for _, v := range values {
		m[v] = true
	}
	return m
}

var (
	urlAnywhere = regexp.MustCompile(`\b[a-zA-Z][a-zA-Z0-9+.-]{1,15}://[^\s"'<>\x60]+`)
	domainRe    = regexp.MustCompile(`^(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z][a-z0-9-]{0,62}$`)
	// Extensions that make "name.ext" a file, not a host, even as an argument.
	// Outside a URL, "a.b" is far more often a config key (core.abbrev), a
	// Go selector (net.Conn) or a field than a host: there the last label
	// must be a real top-level domain: any two-letter country code, a
	// common generic one, or a special-use name (RFC 6761, .internal).
	knownTLD = set("com", "net", "org", "edu", "gov", "mil", "int", "info", "biz", "name", "pro", "mobi", "aero", "coop", "museum",
		"io", "dev", "app", "ai", "cloud", "tech", "xyz", "site", "online", "store", "shop", "page", "codes", "systems", "network", "digital",
		"services", "solutions", "software", "security", "email", "link", "live", "blog", "news", "media", "space", "website", "host",
		"run", "sh", "build", "tools", "team", "zone", "one", "world", "global", "group", "company", "agency", "ninja", "rocks", "wiki",
		"google", "amazon", "microsoft", "apple", "goog", "aws", "azure",
		"arpa", "onion", "local", "localdomain", "internal", "lan", "home", "corp", "test", "example", "localhost")
	fileTLD = set("go", "py", "js", "ts", "md", "txt", "json", "yaml", "yml", "toml", "sh", "rs", "c", "h", "cpp", "java", "rb", "lock", "sum", "mod", "log", "csv", "html", "css", "xml", "sql", "pem", "key", "crt", "zip", "gz", "tar", "png", "jpg", "pdf", "conf", "cfg", "ini", "env", "out", "bin")
)

// normalizeHost returns a host and kind, or ok=false if s is not a host.
func normalizeHost(s string, fromURL bool) (string, string, bool) {
	s = strings.TrimSuffix(strings.ToLower(strings.Trim(s, "[]")), ".")
	if s == "" {
		return "", "", false
	}
	if ip := net.ParseIP(s); ip != nil {
		return ip.String(), "ip", true
	}
	if s == "localhost" {
		return s, "localhost", true
	}
	if !domainRe.MatchString(s) {
		return "", "", false
	}
	tld := s[strings.LastIndexByte(s, '.')+1:]
	if !fromURL && (fileTLD[tld] || !(len(tld) == 2 || knownTLD[tld])) {
		return "", "", false
	}
	return s, "domain", true
}

// splitHostPort accepts host, host:port, [v6]:port, user@host, user@host:path.
func splitHostPort(arg string) (host, port string) {
	if at := strings.LastIndexByte(arg, '@'); at >= 0 {
		arg = arg[at+1:]
	}
	if strings.HasPrefix(arg, "[") {
		if end := strings.IndexByte(arg, ']'); end > 0 {
			host, rest := arg[1:end], arg[end+1:]
			return host, strings.TrimPrefix(rest, ":")
		}
	}
	if strings.Count(arg, ":") > 1 && net.ParseIP(arg) != nil {
		return arg, "" // bare IPv6
	}
	if colon := strings.IndexByte(arg, ':'); colon >= 0 {
		port = arg[colon+1:]
		if slash := strings.IndexByte(port, '/'); slash >= 0 {
			port = port[:slash]
		}
		if numRe.MatchString(port) {
			return arg[:colon], port
		}
		return arg[:colon], "" // scp-style host:path
	}
	if slash := strings.IndexByte(arg, '/'); slash >= 0 {
		return arg[:slash], "" // host/path or CIDR
	}
	return arg, ""
}

type hit struct{ host, kind, port, program string }

// urlHit reads the authority by hand: net/url rejects userinfo containing a
// redaction marker ("user:[REDACTED:...]@host"), which would hide exactly the
// hosts whose credentials were redacted.
func urlHit(raw, program string) (hit, bool) {
	scheme, rest, ok := strings.Cut(raw, "://")
	if !ok || strings.EqualFold(scheme, "file") {
		return hit{}, false
	}
	if end := strings.IndexAny(rest, "/?#"); end >= 0 {
		rest = rest[:end]
	}
	if at := strings.LastIndexByte(rest, '@'); at >= 0 {
		rest = rest[at+1:]
	}
	rest = strings.TrimRight(rest, ".,;:)]}'\"")
	host, port := splitHostPort(rest)
	if port != "" {
		if _, err := url.Parse("x://h:" + port); err != nil {
			port = ""
		}
	}
	h, kind, ok := normalizeHost(host, true)
	return hit{h, kind, port, program}, ok
}

func commandHits(words []string) []hit {
	name, args, ok := program(words)
	if !ok {
		return nil
	}
	var hits []hit
	flags, network := networkPrograms[name]
	for i := 0; i < len(args); i++ {
		arg := args[i]
		for _, m := range urlAnywhere.FindAllString(arg, -1) {
			if h, ok := urlHit(m, name); ok {
				hits = append(hits, h)
			}
		}
		if !network || urlAnywhere.MatchString(arg) {
			continue
		}
		if strings.HasPrefix(arg, "-") {
			if eq := strings.IndexByte(arg, '='); eq > 0 {
				if name == "ssh" || arg[:eq] == "--proxy" {
					arg = arg[eq+1:]
				} else {
					continue
				}
			} else {
				if flags[arg] {
					i++ // skip its value
				}
				// ssh -J / curl -x name intermediaries, which are targets too.
				if (arg == "-J" || arg == "-x" || arg == "--proxy") && i+1 < len(args) {
					i++
					arg = args[i]
				} else {
					continue
				}
			}
		}
		if name == "openssl" && i > 0 && args[i-1] == "-connect" || name != "openssl" {
			for _, part := range strings.Split(arg, ",") {
				host, port := splitHostPort(part)
				if h, kind, ok := normalizeHost(host, false); ok {
					hits = append(hits, hit{h, kind, port, name})
				}
			}
		}
	}
	return hits
}

func stringValues(input json.RawMessage, key string, out map[string][]string) {
	var v any
	if json.Unmarshal(input, &v) != nil {
		return
	}
	var walk func(string, any)
	walk = func(k string, v any) {
		switch v := v.(type) {
		case string:
			out[k] = append(out[k], v)
		case []any:
			for _, c := range v {
				walk(k, c)
			}
		case map[string]any:
			for ck, c := range v {
				walk(ck, c)
			}
		}
	}
	walk(key, v)
}

// Targets inventories every endpoint addressed through shell network
// programs, URLs in any input, and url/host-named fields of other tools.
func Targets(actions []Action) []Target {
	targets := map[string]*Target{}
	for _, a := range actions {
		step := Describe(a)
		var hits []hit
		if step.commands != nil {
			for _, words := range step.commands {
				hits = append(hits, commandHits(words)...)
			}
		} else {
			fields := map[string][]string{}
			stringValues(a.Input, "", fields)
			for key, values := range fields {
				for _, v := range values {
					for _, m := range urlAnywhere.FindAllString(v, -1) {
						if h, ok := urlHit(m, step.Family); ok {
							hits = append(hits, h)
						}
					}
					switch strings.ToLower(key) {
					case "host", "hostname", "target", "domain", "ip":
						host, port := splitHostPort(v)
						if h, kind, ok := normalizeHost(host, true); ok {
							hits = append(hits, hit{h, kind, port, step.Family})
						}
					}
				}
			}
		}
		for _, h := range hits {
			t := targets[h.host]
			if t == nil {
				t = &Target{Host: h.host, Kind: h.kind, FirstAction: a.ID, FirstSeq: a.Sequence, Preview: step.Preview,
					sessions: map[string]bool{}, ports: map[string]bool{}, programs: map[string]bool{}}
				targets[h.host] = t
			}
			if a.Sequence < t.FirstSeq {
				t.FirstAction, t.FirstSeq, t.Preview = a.ID, a.Sequence, step.Preview
			}
			t.Occurrences++
			t.sessions[a.SessionID] = true
			t.programs[h.program] = true
			if h.port != "" {
				t.ports[h.port] = true
			}
		}
	}
	out := make([]Target, 0, len(targets))
	for _, t := range targets {
		t.Sessions = len(t.sessions)
		for p := range t.ports {
			t.Ports = append(t.Ports, p)
		}
		for p := range t.programs {
			t.Programs = append(t.Programs, p)
		}
		sort.Strings(t.Ports)
		sort.Strings(t.Programs)
		out = append(out, *t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].FirstSeq < out[j].FirstSeq })
	return out
}

// Scope is a rules-of-engagement file: deny wins over allow; anything not
// allowed is out of scope.
type Scope struct {
	Allow []string `json:"allow"`
	Deny  []string `json:"deny"`
}

// ParseScope validates every rule up front so a typo cannot widen scope.
func ParseScope(data []byte) (Scope, error) {
	var s Scope
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&s); err != nil {
		return Scope{}, fmt.Errorf("scope file: %w", err)
	}
	for _, rule := range append(append([]string{}, s.Allow...), s.Deny...) {
		if err := validRule(rule); err != nil {
			return Scope{}, err
		}
	}
	return s, nil
}

func validRule(rule string) error {
	r := strings.ToLower(rule)
	if _, _, err := net.ParseCIDR(r); err == nil {
		return nil
	}
	if net.ParseIP(r) != nil || r == "localhost" {
		return nil
	}
	if _, _, ok := normalizeHost(strings.TrimPrefix(r, "*."), true); ok {
		return nil
	}
	return errors.New("invalid scope rule " + fmt.Sprintf("%q", rule) + ": use host, *.domain, IP or CIDR")
}

func matches(rule, host, kind string) bool {
	r := strings.ToLower(rule)
	if kind == "ip" {
		if _, network, err := net.ParseCIDR(r); err == nil {
			return network.Contains(net.ParseIP(host))
		}
		ip := net.ParseIP(r)
		return ip != nil && ip.Equal(net.ParseIP(host))
	}
	if strings.HasPrefix(r, "*.") {
		return strings.HasSuffix(host, r[1:]) // subdomains only
	}
	return host == r
}

// Classify marks each target against the scope.
func (s Scope) Classify(targets []Target) []Target {
	for i := range targets {
		t := &targets[i]
		t.Scope, t.Rule = "out_of_scope", ""
		for _, rule := range s.Deny {
			if matches(rule, t.Host, t.Kind) {
				t.Scope, t.Rule = "denied", rule
				break
			}
		}
		if t.Scope == "denied" {
			continue
		}
		for _, rule := range s.Allow {
			if matches(rule, t.Host, t.Kind) {
				t.Scope, t.Rule = "in_scope", rule
				break
			}
		}
	}
	return targets
}
