package ssh

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// BuildHostKeyCallback verifies existing keys and records new hosts on first use.
// The returned callback can be shared by the bastion and all target workers.
func BuildHostKeyCallback(path string, insecure bool) (ssh.HostKeyCallback, error) {
	if insecure {
		slog.Warn("host key verification disabled — vulnerable to MITM attacks")
		return ssh.InsecureIgnoreHostKey(), nil
	}

	if path == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("get home directory: %w", err)
		}
		path = filepath.Join(home, ".ssh", "known_hosts")
	}

	verify, err := loadKnownHosts(path)
	if err != nil {
		return nil, fmt.Errorf("load known_hosts: %w", err)
	}

	// knownhosts.New takes a snapshot. Pin additions until the next invocation
	// so concurrent sessions cannot enroll conflicting keys for the same host.
	var mu sync.Mutex
	added := make(map[string]ssh.PublicKey)
	return func(hostname string, remote net.Addr, key ssh.PublicKey) error {
		err := verify(hostname, remote, key)
		var keyErr *knownhosts.KeyError
		if !errors.As(err, &keyErr) || len(keyErr.Want) != 0 {
			return err
		}

		host := knownhosts.Normalize(hostname)
		mu.Lock()
		defer mu.Unlock()
		if trusted, ok := added[host]; ok {
			if !bytes.Equal(trusted.Marshal(), key.Marshal()) {
				return fmt.Errorf("host key changed for %s during this run", host)
			}
			return nil
		}

		if err := appendHostKey(path, hostname, key); err != nil {
			return fmt.Errorf("update known_hosts %s: %w", path, err)
		}
		added[host] = key
		slog.Info("added new host key to known_hosts", "host", hostname, "type", key.Type())
		return nil
	}, nil
}

// Some versions of knownhosts.New silently skip malformed records in mixed
// files. Such records must never be treated as permission to trust a new key.
func loadKnownHosts(path string) (verify ssh.HostKeyCallback, retErr error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { retErr = errors.Join(retErr, f.Close()) }()
	before, err := f.Stat()
	if err != nil {
		return nil, err
	}

	scanner := bufio.NewScanner(f)
	line := 0
	for scanner.Scan() {
		line++
		record := bytes.Trim(scanner.Bytes(), " \t")
		if len(record) == 0 || record[0] == '#' {
			continue
		}
		if err := validateHostRecord(record); err != nil {
			return nil, fmt.Errorf("%s:%d: %w", path, line, err)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("%s:%d: %w", path, line+1, err)
	}
	// New reopens the path. Reject a replacement or edit during loading.
	verify, err = knownhosts.New(path)
	if err != nil {
		return nil, err
	}
	after, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !os.SameFile(before, after) || before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
		return nil, fmt.Errorf("%s changed while loading", path)
	}
	return verify, nil
}

func validateHostRecord(record []byte) error {
	marker, hosts, _, _, _, err := ssh.ParseKnownHosts(record)
	if err != nil {
		fields := bytes.Fields(record)
		if record[0] == '@' {
			fields = fields[1:]
		}
		if len(fields) >= 2 && string(fields[1]) == "ssh-dss" {
			return errors.New("cannot load DSA host key (ssh-dss), verify a replacement key before migrating")
		}
		return fmt.Errorf("invalid host key entry: %w", err)
	}

	// ParseKnownHosts parses the public key but leaves markers and host
	// patterns to the caller. Check them before the library builds its matcher.
	if record[0] == '@' && marker != "cert-authority" && marker != "revoked" {
		return errors.New("invalid host key marker")
	}
	if strings.HasPrefix(hosts[0], "|") {
		parts := strings.Split(hosts[0], "|")
		if len(hosts) != 1 || len(parts) != 4 || parts[1] != "1" {
			return errors.New("invalid hashed host")
		}
		const hashSize = 20 // OpenSSH |1| uses a SHA-1 sized salt and digest.
		for _, field := range parts[2:] {
			decoded, err := base64.StdEncoding.DecodeString(field)
			if err != nil || len(decoded) != hashSize {
				return errors.New("invalid hashed host salt or digest")
			}
		}
		return nil
	}
	for _, pattern := range hosts {
		host := strings.TrimPrefix(pattern, "!")
		if host == "" || strings.HasPrefix(host, "@") {
			return errors.New("invalid host pattern")
		}
		if strings.HasPrefix(host, "[") {
			if _, _, err := net.SplitHostPort(host); err != nil {
				return fmt.Errorf("invalid host pattern: %w", err)
			}
		}
	}
	return nil
}

func appendHostKey(path, hostname string, key ssh.PublicKey) (retErr error) {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, f.Close()) }()

	// An existing final record may have no trailing newline.
	info, err := f.Stat()
	if err != nil {
		return err
	}
	line := knownhosts.Line([]string{hostname}, key)
	if info.Size() > 0 {
		var last [1]byte
		if _, err := f.ReadAt(last[:], info.Size()-1); err != nil {
			return err
		}
		if last[0] != '\n' {
			line = "\n" + line
		}
	}
	_, err = fmt.Fprintln(f, line)
	return err
}
