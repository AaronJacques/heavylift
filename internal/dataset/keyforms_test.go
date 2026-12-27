package dataset

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
)

// freshKeys are private keys of every kind, made for this run.
func freshKeys(t *testing.T) map[string]string {
	t.Helper()
	must := func(b []byte, err error) []byte {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	text := func(kind string, der []byte) string {
		return string(pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der}))
	}
	some := func(n int) []byte {
		b := make([]byte, n)
		_, _ = rand.Read(b)
		return b
	}
	big, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	ec, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	_, ed, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	openssh := func(key any, pass string) string {
		t.Helper()
		var b *pem.Block
		if pass == "" {
			b, err = ssh.MarshalPrivateKey(key, "")
		} else {
			b, err = ssh.MarshalPrivateKeyWithPassphrase(key, "", []byte(pass))
		}
		if err != nil {
			t.Fatal(err)
		}
		return string(pem.EncodeToMemory(b))
	}
	old := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: some(1200),
		Headers: map[string]string{"Proc-Type": "4,ENCRYPTED", "DEK-Info": "AES-256-CBC," + strings.ToUpper(fmt.Sprintf("%x", some(16)))}}))
	pgp := strings.Replace(text("PGP PRIVATE KEY BLOCK", some(900)), "-----\n", "-----\nVersion: GnuPG v2\nComment: "+fmt.Sprintf("%x", some(20))+"\n\n", 1)
	return map[string]string{
		"PKCS8 RSA":              text("PRIVATE KEY", must(x509.MarshalPKCS8PrivateKey(big))),
		"PKCS8 EC":               text("PRIVATE KEY", must(x509.MarshalPKCS8PrivateKey(ec))),
		"PKCS8 Ed25519":          text("PRIVATE KEY", must(x509.MarshalPKCS8PrivateKey(ed))),
		"PKCS1":                  text("RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(big)),
		"EC":                     text("EC PRIVATE KEY", must(x509.MarshalECPrivateKey(ec))),
		"OpenSSH Ed25519":        openssh(ed, ""),
		"OpenSSH RSA":            openssh(big, ""),
		"OpenSSH, encrypted":     openssh(ed, "x"),
		"encrypted, OpenSSL's":   old,
		"encrypted, PKCS8":       text("ENCRYPTED PRIVATE KEY", append([]byte{0x30, 0x82, 0x05, 0x1c, 0x30, 0x4e}, some(1310)...)),
		"PGP":                    pgp,
		"PGP without any header": text("PGP PRIVATE KEY BLOCK", some(900)),
	}
}

func inJSON(s string) string {
	b, _ := json.Marshal(map[string]string{"private_key": s})
	return string(b)
}

// eachLine is key with before and after around each of its lines.
func eachLine(key, before, after string) string {
	return before + strings.Join(strings.Split(strings.TrimSpace(key), "\n"), after+before) + after
}

// keyForms are the ways to write a key down. All but packed stay readable.
var keyForms = map[string]func(key string) string{
	"as it is":               func(k string) string { return k },
	"after a word":           func(k string) string { return "the key: " + k },
	"CRLF":                   func(k string) string { return strings.ReplaceAll(k, "\n", "\r\n") },
	"CR":                     func(k string) string { return strings.ReplaceAll(k, "\n", "\r") },
	"a byte order mark":      func(k string) string { return "\ufeff" + k },
	".env, with \\n":         func(k string) string { return `KEY="` + strings.ReplaceAll(k, "\n", `\n`) + `"` },
	".env, over lines":       func(k string) string { return `KEY="` + k + `"` },
	"YAML":                   func(k string) string { return "key: |\n" + eachLine(k, "  ", "\n") },
	"JSON":                   inJSON,
	"JSON in JSON":           func(k string) string { return inJSON(inJSON(k)) },
	"JSON with \\/":          func(k string) string { return strings.ReplaceAll(inJSON(k), "/", `\/`) },
	"Go, a raw string":       func(k string) string { return "const key = `" + k + "`" },
	"Go, line by line":       func(k string) string { return "key := " + eachLine(k, "\t\"", "\\n\" +\n") },
	"C, line by line":        func(k string) string { return "char *key =\n" + eachLine(k, "  \"", "\\n\"\n") },
	"Python, without \\n":    func(k string) string { return "KEY = (\n" + eachLine(k, "  '", "'\n") + ")" },
	"a list":                 func(k string) string { return "[" + eachLine(k, "\n  '", "',") + "\n]" },
	"a patch":                func(k string) string { return eachLine(k, "+", "\n") },
	"a mail's quote":         func(k string) string { return eachLine(k, "> > ", "\n") },
	"a comment":              func(k string) string { return eachLine(k, "// ", "\n") },
	"XML":                    func(k string) string { return "<key>" + k + "</key>" },
	"in one line":            func(k string) string { return strings.ReplaceAll(k, "\n", " ") },
	"an empty line after it": func(k string) string { return strings.Replace(k, "KEY-----\n", "KEY-----\n\n", 1) },
}

// A key is found in every kind and form, in one piece and in many.
func TestPrivateKeysInEveryForm(t *testing.T) {
	for kind, key := range freshKeys(t) {
		sum := PrivateKeys([]byte(key))
		if len(sum) != 1 {
			t.Errorf("%s: %d keys", kind, len(sum))
			continue
		}
		for form, write := range keyForms {
			if kind == "PGP" && form == "in one line" {
				continue // nobody can tell where its comment ends
			}
			text := write(key)
			if len(PrivateKeys([]byte(text))) != 1 {
				t.Errorf("%s, %s: not found", kind, form)
			}
			k := &keyFinder{whole: true}
			for rest := strings.Repeat("some words\n", 100) + text; rest != ""; {
				n := min(700, len(rest))
				_, _ = k.Write([]byte(rest[:n]))
				rest = rest[n:]
			}
			if !k.found {
				t.Errorf("%s, %s: not found in pieces", kind, form)
			}
		}
	}
	// These say in words where a line ends.
	for _, kind := range []string{"PKCS8 RSA", "PKCS8 EC", "PKCS8 Ed25519", "PKCS1", "EC", "OpenSSH Ed25519", "OpenSSH RSA", "OpenSSH, encrypted", "encrypted, PKCS8"} {
		key := freshKeys(t)[kind]
		for _, end := range []string{`" & vbCrLf & "`, `" . PHP_EOL . "`, "&#10;", "<br>", "\n12: "} {
			if text := strings.ReplaceAll(key, "\n", end); len(PrivateKeys([]byte(text))) != 1 {
				t.Errorf("%s, with %s: not found", kind, end)
			}
		}
	}
}

// What only quotes the line that announces a key holds none, whatever long
// words come after it.
func TestWordsAboutKeysAreNoKey(t *testing.T) {
	const line = "-----BEGIN PRIVATE KEY-----"
	hex := fmt.Sprintf("%x", make([]byte, 0))
	for i := range 32 {
		hex += fmt.Sprintf("%02x", i*37%251)
	}
	for name, text := range map[string]string{
		"a Java test":          "assertTrue(text.startsWith(\"" + line + "\"));\n}\n\n@Test\nvoid shouldRejectCertificatesIssuedByAnUnknownAuthority() {\n",
		"a Go test":            "if !strings.HasPrefix(s, \"" + line + "\") {\n\tt.Fatal(s)\n}\n}\n\nfunc TestTheServerRefusesConnectionsWithoutAnyCertificate(t *testing.T) {\n",
		"a manual, a checksum": "The file starts with `" + line + "`.\n\nsha256: " + hex + "\n",
		"a table, a checksum":  "starts: " + line + "\nchecksum: " + hex + "\n",
		"the alphabet":         "const start = \"" + line + "\"\nconst alphabet = \"ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/\"\n",
		"a path":               "grep -r '" + line + "' src/main/java/com/example/webapp/security/certificates/KeyLoader\n",
		"no key in it":         line + "\nMIIEvQIBADANBg...\n-----END PRIVATE KEY-----\n",
		"a placeholder":        line + "\n" + strings.Repeat("X", 64) + "\n-----END PRIVATE KEY-----\n",
		"the line in Base64":   base64.StdEncoding.EncodeToString([]byte("It starts with " + line + " and then shouldRejectCertificatesIssuedByAnUnknownAuthority")),
		"pictures in Base64":   strings.Repeat("LS0tLS1CRUdJTiBDRVJUSUZJQ0FURS0tLS0t", 40),
	} {
		if n := len(PrivateKeys([]byte(text))); n != 0 {
			t.Errorf("%s: %d keys", name, n)
		}
		k := &keyFinder{whole: true}
		if _, _ = k.Write([]byte(text)); k.found {
			t.Errorf("%s: found", name)
		}
	}
}

// A key that is packed in Base64 once more, alone or in a file, is the same
// key.
func TestPrivateKeysPackedInBase64(t *testing.T) {
	std, url := base64.StdEncoding.EncodeToString, base64.RawURLEncoding.EncodeToString
	folded := func(s string) string {
		var lines []string
		for ; len(s) > 76; s = s[76:] {
			lines = append(lines, s[:76])
		}
		return strings.Join(append(lines, s), "\n    ")
	}
	for kind, key := range freshKeys(t) {
		sum := PrivateKeys([]byte(key))[0]
		for name, text := range map[string]string{
			"a Kubernetes secret":       "data:\n  tls.crt: LS0tLS1CRUdJTi\n  tls.key: " + std([]byte(key)) + "\n",
			"folded":                    "  tls.key: |\n    " + folded(std([]byte(key))) + "\n",
			"for a URL":                 "https://example.com/?key=" + url([]byte(key)),
			"Google's file":             "GOOGLE_CREDENTIALS=" + std([]byte(inJSON(key))),
			"Google's file, a space":    "GOOGLE_CREDENTIALS=" + std([]byte(" "+inJSON(key))),
			"Google's file, two":        "GOOGLE_CREDENTIALS=" + std([]byte("  "+inJSON(key))),
			"after a certificate":       "bundle: " + std([]byte(keyText("CERTIFICATE")+key)),
			"in JSON, right after a \\": `{"key": "\n` + std([]byte(key)) + `"}`,
		} {
			if got := PrivateKeys([]byte(text)); len(got) != 1 || got[0] != sum {
				t.Errorf("%s, %s: %d keys", kind, name, len(got))
			}
			for _, whole := range []bool{false, true} {
				k := &keyFinder{whole: whole}
				for rest := strings.Repeat("some words\n", 100) + text; rest != ""; {
					n := min(900, len(rest))
					_, _ = k.Write([]byte(rest[:n]))
					rest = rest[n:]
				}
				if !k.found {
					t.Errorf("%s, %s: not found in pieces, whole %v", kind, name, whole)
				}
			}
		}
	}
}
