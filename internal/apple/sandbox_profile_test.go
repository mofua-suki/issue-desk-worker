package apple

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"issue-desk-worker/internal/config"
	"issue-desk-worker/internal/fleetconfig"
)

type profileExpr struct {
	atom string
	list []profileExpr
}

// parseProfile parses the generated seatbelt expressions, including quoted regexes.
func parseProfile(s string) ([]profileExpr, error) {
	i := 0
	var parse func() (profileExpr, error)
	parse = func() (profileExpr, error) {
		for i < len(s) && (s[i] == ' ' || s[i] == '\n' || s[i] == '\t') {
			i++
		}
		if i >= len(s) {
			return profileExpr{}, fmt.Errorf("unexpected end")
		}
		if s[i] == '(' {
			i++
			var x profileExpr
			x.list = []profileExpr{}
			for {
				for i < len(s) && (s[i] == ' ' || s[i] == '\n' || s[i] == '\t') {
					i++
				}
				if i >= len(s) {
					return x, fmt.Errorf("unclosed expression")
				}
				if s[i] == ')' {
					i++
					return x, nil
				}
				child, err := parse()
				if err != nil {
					return x, err
				}
				x.list = append(x.list, child)
			}
		}
		start := i
		if s[i] == '#' && i+1 < len(s) && s[i+1] == '"' {
			i++
		}
		if s[i] == '"' {
			i++
			for i < len(s) {
				if s[i] == '\\' {
					i += 2
					continue
				}
				if s[i] == '"' {
					i++
					return profileExpr{atom: s[start:i]}, nil
				}
				i++
			}
			return profileExpr{}, fmt.Errorf("unclosed string")
		}
		for i < len(s) && !strings.ContainsRune("() \n\t", rune(s[i])) {
			i++
		}
		if i == start {
			return profileExpr{}, fmt.Errorf("unexpected character")
		}
		return profileExpr{atom: s[start:i]}, nil
	}
	var out []profileExpr
	for strings.TrimSpace(s[i:]) != "" {
		x, err := parse()
		if err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, nil
}

func profileFilter(x profileExpr, path, ext string) (bool, error) {
	if len(x.list) < 2 {
		return false, fmt.Errorf("invalid filter: %#v", x)
	}
	name := x.list[0].atom
	switch name {
	case "require-all", "require-any":
		result := name == "require-all"
		for _, child := range x.list[1:] {
			matched, err := profileFilter(child, path, ext)
			if err != nil {
				return false, err
			}
			if name == "require-all" {
				result = result && matched
			} else {
				result = result || matched
			}
		}
		return result, nil
	case "literal", "subpath", "regex", "extension", "target", "sysctl-name":
		if len(x.list) != 2 {
			return false, fmt.Errorf("invalid %s", name)
		}
		raw := strings.TrimPrefix(x.list[1].atom, "#")
		value, err := strconv.Unquote(raw)
		if err != nil { // target children is a known non-file filter
			if name == "target" && raw == "children" {
				return false, nil
			}
			return false, err
		}
		switch name {
		case "literal":
			return path == value, nil
		case "subpath":
			return path == value || strings.HasPrefix(path, strings.TrimRight(value, "/")+"/"), nil
		case "regex":
			return regexp.MatchString(value, path)
		case "extension":
			return ext == value, nil
		default:
			return false, nil
		}
	default:
		return false, fmt.Errorf("unknown filter %q", name)
	}
}

func profileAllows(profile []profileExpr, operation, path, ext string) (bool, error) {
	allowed := false
	for _, rule := range profile {
		if len(rule.list) == 0 {
			return false, fmt.Errorf("invalid rule")
		}
		action := rule.list[0].atom
		if action != "allow" && action != "deny" {
			if action == "version" {
				continue
			}
			return false, fmt.Errorf("unknown rule %q", action)
		}
		opMatch := false
		var filters []profileExpr
		for _, part := range rule.list[1:] {
			if part.list != nil {
				filters = append(filters, part)
				continue
			}
			op := part.atom
			if op == "default" || op == operation || strings.HasSuffix(op, "*") && strings.HasPrefix(operation, strings.TrimSuffix(op, "*")) {
				opMatch = true
			}
		}
		filterMatch := len(filters) == 0
		for _, filter := range filters {
			ok, err := profileFilter(filter, path, ext)
			if err != nil {
				return false, err
			}
			filterMatch = filterMatch || ok
		}
		if opMatch && filterMatch {
			allowed = action == "allow"
		}
	}
	return allowed, nil
}

func TestGeneratedProfileDevicesAndIsolation(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(home, "Library/Caches/issue-desk/apple/worker")
	tree := filepath.Join(root, "checkout-123")
	token := filepath.Join(home, ".issue-desk/token")
	runner := Runner{Root: root, Bootstrap: config.Bootstrap{ServerTokenFile: token}, Config: fleetconfig.Configuration{Fleet: fleetconfig.Fleet{WorkerTokenFile: filepath.Join(home, ".issue-desk/worker-token")}}}
	profile, err := parseProfile(runner.profile(tree, filepath.Join(root, "home-123")))
	if err != nil {
		t.Fatal(err)
	}
	check := func(op, path, ext string, want bool) {
		t.Helper()
		got, err := profileAllows(profile, op, path, ext)
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("%s %s extension=%q: got %v want %v", op, path, ext, got, want)
		}
	}
	const pty = "com.apple.sandbox.pty"
	check("pseudo-tty", "", "", true)
	for _, tc := range []struct {
		path, ext    string
		write, ioctl bool
	}{
		{"/dev/dtracehelper", "", true, true}, {"/dev/null", "", true, false}, {"/dev/tty", "", true, false}, {"/dev/ptmx", "", true, true},
		{"/dev/ttys0", pty, true, true}, {"/dev/ttys123", pty, true, true}, {"/dev/ttys0", "", false, false},
		{"/dev/ttys", pty, false, false}, {"/dev/ttysa", pty, false, false}, {"/dev/ttyp0", pty, false, false}, {"/dev/disk0", pty, false, false},
	} {
		check("file-write-data", tc.path, tc.ext, tc.write)
		check("file-ioctl", tc.path, tc.ext, tc.ioctl)
		check("file-read-data", tc.path, tc.ext, true)
	}
	for _, path := range []string{filepath.Join(home, ".issue-desk"), token, filepath.Join(root, "control"), filepath.Join(root, "control/runner.lock"), filepath.Join(home, ".ssh/id_ed25519"), filepath.Join(home, "Documents/file"), filepath.Join(home, "Library/Keychains/login.keychain-db")} {
		check("file-read-data", path, "", false)
		check("file-write-data", path, "", false)
	}
	check("file-write-data", filepath.Join(tree, "source.swift"), "", true)
}
