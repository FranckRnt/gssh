package ssh

import (
	"crypto/ed25519"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

func testHostKey(t *testing.T) ssh.PublicKey {
	t.Helper()
	public, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ssh.NewPublicKey(public)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func hostFile(t *testing.T, data string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "known_hosts")
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func checkHostFile(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Errorf("known_hosts = %q, want %q", got, want)
	}
}

func TestRejectMalformedKnownHosts(t *testing.T) {
	valid := knownhosts.Line([]string{"other.test"}, testHostKey(t))
	for name, line := range map[string]string{
		"bad key":              "target.test ssh-ed25519 invalid!",
		"truncated":            "target.test",
		"invalid marker":       "@unknown " + valid,
		"two markers":          "@revoked @cert-authority " + valid,
		"invalid hash":         strings.Replace(valid, "other.test", "|1|!|!", 1),
		"invalid port syntax":  strings.Replace(valid, "other.test", "[target.test]", 1),
		"missing negated host": "!, " + strings.SplitN(valid, " ", 2)[1],
		"key type mismatch":    strings.Replace(valid, "ssh-ed25519", "ssh-rsa", 1),
	} {
		t.Run(name, func(t *testing.T) {
			data := "# header\n" + valid + "\n" + line + "\n"
			path := hostFile(t, data)
			if _, err := BuildHostKeyCallback(path, false); err == nil || !strings.Contains(err.Error(), path+":3") {
				t.Fatalf("want file and line 3, got %v", err)
			}
			checkHostFile(t, path, data)
		})
	}
}

func TestHostKeyVerification(t *testing.T) {
	trusted, other := testHostKey(t), testHostKey(t)
	const addr = "target.test:2222"
	line := knownhosts.Line([]string{addr}, trusted)
	hash := knownhosts.HashHostname(knownhosts.Normalize(addr))
	hashed := knownhosts.Line([]string{hash}, trusted)
	for _, tc := range []struct {
		name, record string
		key          ssh.PublicKey
		accept       bool
	}{
		{"known", line, trusted, true},
		{"changed", line, other, false},
		{"hashed", hashed, trusted, true},
		{"hashed changed", hashed, other, false},
		{"revoked", "@revoked " + line, trusted, false},
		{"wildcard", knownhosts.Line([]string{"[*.test]:2222"}, trusted), trusted, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := "\n  # comment\r\n" + tc.record + " trailing comment\r\n"
			path := hostFile(t, data)
			verify, err := BuildHostKeyCallback(path, false)
			if err != nil {
				t.Fatal(err)
			}
			err = verify(addr, &net.TCPAddr{Port: 2222}, tc.key)
			if (err == nil) != tc.accept {
				t.Errorf("want accept=%t, got %v", tc.accept, err)
			}
			checkHostFile(t, path, data)
		})
	}
}

func TestConcurrentHostEnrollment(t *testing.T) {
	for _, initial := range []string{"", "# no final newline"} {
		path := hostFile(t, initial)
		verify, err := BuildHostKeyCallback(path, false)
		if err != nil {
			t.Fatal(err)
		}
		key := testHostKey(t)
		remote := &net.TCPAddr{Port: 22}
		const addr = "new.test:22"
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				if err := verify(addr, remote, key); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		if err := verify(addr, remote, testHostKey(t)); err == nil {
			t.Error("accepted a different key after enrollment")
		}
		if initial != "" {
			initial += "\n"
		}
		checkHostFile(t, path, initial+knownhosts.Line([]string{addr}, key)+"\n")
	}
}

func TestDSAHostKeyDiagnostic(t *testing.T) {
	path := hostFile(t, "legacy.test ssh-dss invalid!\n")
	if _, err := BuildHostKeyCallback(path, false); err == nil || !strings.Contains(err.Error(), "DSA") {
		t.Fatalf("want DSA migration guidance, got %v", err)
	}
}

func TestBastionAndTargetKeys(t *testing.T) {
	bastion, target := testHostKey(t), testHostKey(t)
	const jump = "jump.test:22"
	const dest = "target.test:22"
	initial := knownhosts.Line([]string{jump}, bastion) + "\n"
	path := hostFile(t, initial)
	verify, err := BuildHostKeyCallback(path, false)
	if err != nil {
		t.Fatal(err)
	}
	remote := &net.TCPAddr{Port: 22}
	if err := verify(jump, remote, bastion); err != nil {
		t.Fatal(err)
	}
	if err := verify(dest, remote, target); err != nil {
		t.Fatal(err)
	}
	if err := verify(dest, remote, bastion); err == nil {
		t.Error("accepted bastion key for the target")
	}
	checkHostFile(t, path, initial+knownhosts.Line([]string{dest}, target)+"\n")
}

func TestInsecureBypassesKnownHosts(t *testing.T) {
	path := hostFile(t, "invalid\n")
	for _, file := range []string{path, path + ".missing"} {
		verify, err := BuildHostKeyCallback(file, true)
		if err != nil {
			t.Fatal(err)
		}
		for _, addr := range []string{"bastion.test:22", "target.test:22"} {
			if err := verify(addr, &net.TCPAddr{Port: 22}, testHostKey(t)); err != nil {
				t.Fatal(err)
			}
		}
	}
	checkHostFile(t, path, "invalid\n")
	if _, err := os.Stat(path + ".missing"); !os.IsNotExist(err) {
		t.Fatalf("insecure mode touched missing file: %v", err)
	}
}
