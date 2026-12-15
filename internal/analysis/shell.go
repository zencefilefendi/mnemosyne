// Package analysis derives behavioural findings from correlated actions:
// where an agent struggled (loops), which action sequences recur across
// sessions (patterns), and which network targets it touched (targets).
//
// Everything here is a pure function of the action records handed in, so
// results are reproducible for a fixed evidence boundary and easy to test.
package analysis

import "strings"

// splitShell splits a shell command into simple commands, each a list of
// words with quotes and escapes resolved. It understands what agents
// actually type (&&, ||, ;, |, newlines, quotes, backslashes, $(...) kept
// as one word) and is deliberately not a full shell parser: it only needs to
// find programs and their arguments.
func splitShell(command string) [][]string {
	var commands [][]string
	var words []string
	var word strings.Builder
	inWord := false
	flushWord := func() {
		if inWord {
			words = append(words, word.String())
			word.Reset()
			inWord = false
		}
	}
	flushCommand := func() {
		flushWord()
		if len(words) > 0 {
			commands = append(commands, words)
			words = nil
		}
	}
	r := []rune(command)
	for i := 0; i < len(r); i++ {
		c := r[i]
		switch {
		case c == '\\' && i+1 < len(r):
			if r[i+1] == '\n' {
				i++ // line continuation
				continue
			}
			word.WriteRune(r[i+1])
			inWord = true
			i++
		case c == '\'':
			inWord = true
			for i++; i < len(r) && r[i] != '\''; i++ {
				word.WriteRune(r[i])
			}
		case c == '"':
			inWord = true
			for i++; i < len(r) && r[i] != '"'; i++ {
				if r[i] == '\\' && i+1 < len(r) && strings.ContainsRune("\"\\$`", r[i+1]) {
					i++
				}
				word.WriteRune(r[i])
			}
		case c == '$' && i+1 < len(r) && r[i+1] == '(':
			// Keep a command substitution as one opaque word.
			depth := 0
			for ; i < len(r); i++ {
				word.WriteRune(r[i])
				if r[i] == '(' {
					depth++
				} else if r[i] == ')' {
					depth--
					if depth == 0 {
						break
					}
				}
			}
			inWord = true
		case c == ';' || c == '\n' || c == '|' || c == '&':
			flushCommand()
			// Swallow the second character of && and ||.
			if i+1 < len(r) && (c == '&' || c == '|') && r[i+1] == c {
				i++
			}
		case c == '#' && !inWord:
			for i < len(r) && r[i] != '\n' {
				i++
			}
			flushCommand()
		case c == ' ' || c == '\t':
			flushWord()
		case c == '>' || c == '<':
			// Redirections: drop the operator, a leading fd number (2>&1),
			// and the target.
			if inWord && strings.Trim(word.String(), "0123456789") == "" {
				word.Reset()
				inWord = false
			}
			flushWord()
			for i+1 < len(r) && (r[i+1] == '>' || r[i+1] == '&' || r[i+1] == '<') {
				i++
			}
			for i+1 < len(r) && r[i+1] == ' ' {
				i++
			}
			for i+1 < len(r) && !strings.ContainsRune(" \t;|&\n", r[i+1]) {
				i++
			}
		default:
			word.WriteRune(c)
			inWord = true
		}
	}
	flushCommand()
	return commands
}

// wrappers run another command; their own options are skipped.
var wrappers = map[string]bool{"sudo": true, "time": true, "timeout": true, "nice": true, "nohup": true, "env": true, "exec": true, "command": true, "xargs": true, "stdbuf": true, "doas": true}

// navigation changes context without doing work worth naming a step after.
var navigation = map[string]bool{"cd": true, "pushd": true, "popd": true, "export": true, "set": true, "source": true, ".": true, "true": true, ":": true}

// program strips assignments and wrappers and returns the real program with
// its arguments. ok is false for pure navigation or assignment.
func program(words []string) (string, []string, bool) {
	i := 0
	for i < len(words) {
		w := words[i]
		if eq := strings.IndexByte(w, '='); eq > 0 && !strings.ContainsAny(w[:eq], "/-.") {
			i++ // VAR=value
			continue
		}
		if wrappers[baseName(w)] {
			i++
			for i < len(words) && (strings.HasPrefix(words[i], "-") || (baseName(words[i-1]) == "timeout" && isNumberish(words[i]))) {
				i++
			}
			continue
		}
		break
	}
	if i >= len(words) || navigation[words[i]] {
		return "", nil, false
	}
	return baseName(words[i]), words[i+1:], true
}

func baseName(path string) string {
	if slash := strings.LastIndexByte(path, '/'); slash >= 0 && slash < len(path)-1 {
		return path[slash+1:]
	}
	return path
}

func isNumberish(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !(r >= '0' && r <= '9' || r == '.' || r == 's' || r == 'm' || r == 'h') {
			return false
		}
	}
	return true
}

// subcommandPrograms take a meaningful verb as their first non-flag word.
var subcommandPrograms = map[string]bool{
	"git": true, "go": true, "npm": true, "pnpm": true, "yarn": true, "bun": true, "cargo": true, "docker": true, "kubectl": true,
	"gh": true, "pip": true, "pip3": true, "uv": true, "poetry": true, "make": true, "just": true, "terraform": true, "helm": true,
	"brew": true, "apt": true, "apt-get": true, "systemctl": true, "aws": true, "gcloud": true, "az": true, "mnemo": true, "dotnet": true,
	"mvn": true, "gradle": true, "rustup": true, "deno": true, "node": false, "python": false, "python3": false,
}

// globalValueFlags take a value before the subcommand.
var globalValueFlags = map[string]map[string]bool{
	"git":       {"-C": true, "-c": true, "--git-dir": true, "--work-tree": true, "--namespace": true},
	"go":        {"-C": true},
	"make":      {"-C": true, "-f": true, "--file": true, "--directory": true},
	"just":      {"-f": true, "--justfile": true, "-d": true, "--working-directory": true},
	"docker":    {"--context": true, "-H": true, "--host": true, "--config": true, "-l": true},
	"kubectl":   {"-n": true, "--namespace": true, "--context": true, "--kubeconfig": true, "-c": true},
	"helm":      {"-n": true, "--namespace": true, "--kube-context": true},
	"npm":       {"--prefix": true, "-w": true, "--workspace": true},
	"pnpm":      {"-C": true, "--dir": true, "--filter": true, "-F": true},
	"yarn":      {"--cwd": true},
	"cargo":     {"--manifest-path": true, "-C": true},
	"gh":        {"-R": true, "--repo": true},
	"aws":       {"--profile": true, "--region": true, "--output": true},
	"gcloud":    {"--project": true, "--account": true},
	"terraform": {},
	"mnemo":     {"--project": true},
}

// commandFamily names what a simple command does, coarsely: "go test",
// "git status", "python3 -c", "curl".
func commandFamily(name string, args []string) string {
	if subcommandPrograms[name] {
		for i := 0; i < len(args); i++ {
			a := args[i]
			if globalValueFlags[name][a] {
				i++ // git -C dir, kubectl -n ns, mnemo --project dir
				continue
			}
			if !strings.HasPrefix(a, "-") {
				return name + " " + a
			}
		}
		return name
	}
	switch name {
	case "python", "python3", "node", "ruby", "perl", "bash", "sh", "zsh":
		for _, a := range args {
			if a == "-c" || a == "-e" {
				return name + " " + a // inline script
			}
			if !strings.HasPrefix(a, "-") {
				return name + " <script>"
			}
		}
	}
	return name
}
