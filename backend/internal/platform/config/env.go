package config

import (
	"bufio"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"strings"
	"time"
)

const prefix = "EVE_COMPANION__"

// Error names the key that is wrong and why. It never carries a value: values may be secrets.
type Error struct {
	Key     string
	Reason  string
	Missing bool
}

func (e *Error) Error() string {
	if e.Missing {
		return fmt.Sprintf("configuration: %s is required", e.Key)
	}
	return fmt.Sprintf("configuration: %s: %s", e.Key, e.Reason)
}

func invalid(key, reason string) *Error { return &Error{Key: key, Reason: reason} }

// Pair is one key and value of the environment or a .env file.
type Pair struct{ Key, Value string }

// env is the validated key/value source. Blank values count as absent.
type env struct{ vars map[string]string }

func newEnv(pairs []Pair) (*env, error) {
	known := map[string]bool{}
	for _, k := range KnownKeys() {
		known[k] = true
	}
	e := &env{vars: map[string]string{}}
	for _, p := range pairs {
		if !strings.HasPrefix(p.Key, prefix) {
			continue
		}
		if !known[p.Key] {
			return nil, invalid(p.Key, "unknown configuration key")
		}
		e.vars[p.Key] = strings.TrimSpace(p.Value)
	}
	return e, nil
}

func key(section, name string) string { return prefix + section + "__" + name }

func (e *env) opt(section, name string) string { return e.vars[key(section, name)] }

func (e *env) required(section, name string) (string, error) {
	v := e.opt(section, name)
	if v == "" {
		return "", &Error{Key: key(section, name), Missing: true}
	}
	return v, nil
}

func (e *env) flag(section, name string, def bool) (bool, error) {
	switch e.opt(section, name) {
	case "":
		return def, nil
	case "true":
		return true, nil
	case "false":
		return false, nil
	}
	return false, invalid(key(section, name), "expected true or false")
}

func (e *env) uint(section, name string, bits int, def uint64) (uint64, error) {
	raw := e.opt(section, name)
	if raw == "" {
		return def, nil
	}
	n, err := strconv.ParseUint(raw, 10, bits)
	switch {
	case err == nil && n > 0:
		return n, nil
	case errors.Is(err, strconv.ErrRange):
		return 0, invalid(key(section, name), "value is too large")
	}
	return 0, invalid(key(section, name), "expected a positive integer")
}

func (e *env) u32(section, name string, def uint32) (uint32, error) {
	n, err := e.uint(section, name, 32, uint64(def))
	return uint32(n), err
}

func (e *env) u64(section, name string, def uint64) (uint64, error) {
	return e.uint(section, name, 64, def)
}

func (e *env) secs(section, name string, def uint64) (time.Duration, error) {
	n, err := e.uint(section, name, 63, def)
	if err != nil {
		return 0, err
	}
	if n > uint64(1<<62)/uint64(time.Second) {
		return 0, invalid(key(section, name), "value is too large")
	}
	return time.Duration(n) * time.Second, nil
}

func (e *env) millis(section, name string, def uint64) (time.Duration, error) {
	n, err := e.uint(section, name, 63, def)
	if err != nil {
		return 0, err
	}
	if n > uint64(1<<62)/uint64(time.Millisecond) {
		return 0, invalid(key(section, name), "value is too large")
	}
	return time.Duration(n) * time.Millisecond, nil
}

// Load reads dotenv (skipped when absent; parent directories are not searched) and overlays the
// process environment, given as KEY=VALUE strings. A malformed file is rejected whole, naming the
// line but never its content.
func Load(dotenv string, environ []string) (*Config, error) {
	pairs, err := readDotenv(dotenv)
	if err != nil {
		return nil, err
	}
	for _, kv := range environ {
		k, v, ok := strings.Cut(kv, "=")
		if ok && strings.HasPrefix(k, prefix) {
			pairs = append(pairs, Pair{k, v})
		}
	}
	return FromPairs(pairs)
}

// BindAddr is the configured listen address, read the way Load reads it: dotenv first, the process
// environment over it. It is empty when neither sets it. The container health probe uses it so it
// asks the address the server listens on, without needing the rest of the configuration to be
// valid.
func BindAddr(dotenv string, environ []string) string {
	pairs, _ := readDotenv(dotenv) // a file the server cannot read stops the server, not the probe
	for _, kv := range environ {
		if k, v, ok := strings.Cut(kv, "="); ok && strings.HasPrefix(k, prefix) {
			pairs = append(pairs, Pair{k, v})
		}
	}
	var out string
	for _, p := range pairs {
		if p.Key == key("APP", "BIND_ADDR") {
			out = strings.TrimSpace(p.Value)
		}
	}
	return out
}

func readDotenv(path string) ([]Pair, error) {
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, invalid(".env", "file cannot be read")
	}
	defer f.Close()
	var pairs []Pair
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := parseDotenvLine(line)
		if !ok {
			return nil, invalid(".env", fmt.Sprintf("line %d cannot be parsed", n))
		}
		pairs = append(pairs, Pair{k, v})
	}
	if sc.Err() != nil {
		return nil, invalid(".env", "file cannot be read")
	}
	return pairs, nil
}

func parseDotenvLine(line string) (k, v string, ok bool) {
	line = strings.TrimPrefix(line, "export ")
	k, raw, found := strings.Cut(line, "=")
	k = strings.TrimSpace(k)
	if !found || k == "" {
		return "", "", false
	}
	for _, r := range k {
		if !(r == '_' || r == '.' || r >= '0' && r <= '9' || r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z') {
			return "", "", false
		}
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return k, "", true
	}
	if q := raw[0]; q == '"' || q == '\'' {
		end := strings.IndexByte(raw[1:], q)
		if end < 0 {
			return "", "", false
		}
		rest := strings.TrimSpace(raw[end+2:])
		if rest != "" && !strings.HasPrefix(rest, "#") {
			return "", "", false
		}
		return k, raw[1 : end+1], true
	}
	if i := strings.Index(raw, " #"); i >= 0 {
		raw = strings.TrimSpace(raw[:i])
	}
	return k, raw, true
}
