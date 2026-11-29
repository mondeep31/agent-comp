package auth

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeKeys(t *testing.T, lines ...string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "keys")
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestGenerateAndAuthenticate(t *testing.T) {
	tokA, lineA, err := Generate("agent-a")
	if err != nil {
		t.Fatal(err)
	}
	tokB, lineB, _ := Generate("agent-b")
	if !strings.HasPrefix(tokA, TokenPrefix) {
		t.Fatalf("token %q lacks prefix", tokA)
	}
	k, err := Load(writeKeys(t, "# comment", "", lineA, lineB))
	if err != nil {
		t.Fatal(err)
	}
	for tok, want := range map[string]string{tokA: "agent-a", tokB: "agent-b"} {
		if got, ok := k.Authenticate(tok); !ok || got != want {
			t.Errorf("Authenticate = %q, %v; want %q", got, ok, want)
		}
	}
	for _, bad := range []string{"", "ac_nope", tokA + "x"} {
		if _, ok := k.Authenticate(bad); ok {
			t.Errorf("token %q accepted", bad)
		}
	}
}

func TestLoadRejectsMalformedFiles(t *testing.T) {
	_, line, _ := Generate("a")
	cases := map[string][]string{
		"no separator":   {"abc"},
		"short digest":   {"a:abcd"},
		"same key twice": {line, line + " # again"},
	}
	for name, lines := range cases {
		if _, err := Load(writeKeys(t, lines...)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := Load(""); err == nil {
		t.Error("empty path accepted")
	}
}

func TestReloadKeepsOldKeysOnError(t *testing.T) {
	tok, line, _ := Generate("a")
	p := writeKeys(t, line)
	k, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("garbage\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := k.Reload(); err == nil {
		t.Fatal("reload of a bad file succeeded")
	}
	if _, ok := k.Authenticate(tok); !ok {
		t.Fatal("old key lost after failed reload")
	}
}

func TestGenerateRejectsBadNames(t *testing.T) {
	for _, n := range []string{"", "a:b", "a b", "#a"} {
		if _, _, err := Generate(n); err == nil {
			t.Errorf("name %q accepted", n)
		}
	}
}

func TestSeveralKeysPerNameAndComments(t *testing.T) {
	oldTok, oldLine, _ := Generate("agent")
	newTok, newLine, _ := Generate("agent")
	k, err := Load(writeKeys(t, oldLine+" # created 2026-11-01", newLine))
	if err != nil {
		t.Fatal(err)
	}
	for _, tok := range []string{oldTok, newTok} {
		if name, ok := k.Authenticate(tok); !ok || name != "agent" {
			t.Fatalf("Authenticate = %q, %v", name, ok)
		}
	}
	got := k.Entries()
	if len(got) != 2 || got[0].Comment != "created 2026-11-01" || got[1].Comment != "" ||
		len(got[0].ID) != IDLen || got[0].ID == got[1].ID || !strings.HasPrefix(oldLine, "agent:"+got[0].ID) {
		t.Fatalf("Entries = %+v", got)
	}
	if !k.Has("agent") || k.Has("other") {
		t.Fatal("Has")
	}
}

func TestAppendAndRemoveKeys(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "api-keys")
	tokA, lineA, _ := Generate("a")
	tokB1, lineB1, _ := Generate("b")
	tokB2, lineB2, _ := Generate("b")
	for _, l := range []string{lineA, lineB1, lineB2} {
		if err := AppendKey(p, l, "created today"); err != nil {
			t.Fatal(err)
		}
	}
	if err := AppendKey(p, lineA, ""); err == nil {
		t.Fatal("appended the same key twice")
	}
	if err := AppendKey(p, "nonsense", ""); err == nil {
		t.Fatal("appended an invalid line")
	}
	if st, err := os.Stat(p); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v, %v", st.Mode(), err)
	}
	// A hand-written comment survives edits.
	data, _ := os.ReadFile(p)
	if err := os.WriteFile(p, append([]byte("# operator note\n"), data...), 0o600); err != nil {
		t.Fatal(err)
	}

	keys, err := ReadFile(p)
	if err != nil || len(keys) != 3 {
		t.Fatalf("ReadFile = %+v, %v", keys, err)
	}
	b1 := keys[1].ID
	removed, err := RemoveKeys(p, func(k KeyInfo) bool { return k.ID == b1 })
	if err != nil || len(removed) != 1 || removed[0].Name != "b" {
		t.Fatalf("RemoveKeys = %+v, %v", removed, err)
	}
	k, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	for tok, want := range map[string]bool{tokA: true, tokB1: false, tokB2: true} {
		if _, ok := k.Authenticate(tok); ok != want {
			t.Errorf("after rotation, token valid = %v, want %v", ok, want)
		}
	}
	if removed, err := RemoveKeys(p, func(k KeyInfo) bool { return k.ID == "missing" }); err != nil || removed != nil {
		t.Fatalf("no match = %+v, %v", removed, err)
	}
	if _, err := RemoveKeys(p, func(k KeyInfo) bool { return k.Name == "b" }); err != nil {
		t.Fatal(err)
	}
	data, _ = os.ReadFile(p)
	if !strings.HasPrefix(string(data), "# operator note\n") || strings.Count(string(data), "\n") != 2 {
		t.Fatalf("file after removals:\n%s", data)
	}
	if st, _ := os.Stat(p); st.Mode().Perm() != 0o600 {
		t.Fatalf("mode after remove = %v", st.Mode())
	}
}

func TestEditsKeepTheFilesMode(t *testing.T) {
	p := filepath.Join(t.TempDir(), "api-keys")
	_, line, _ := Generate("a")
	if err := os.WriteFile(p, []byte(line+"\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	_, line2, _ := Generate("b")
	if err := AppendKey(p, line2, ""); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(p); st.Mode().Perm() != 0o640 {
		t.Fatalf("mode after append = %v", st.Mode())
	}
	if _, err := RemoveKeys(p, func(k KeyInfo) bool { return k.Name == "a" }); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(p); st.Mode().Perm() != 0o640 {
		t.Fatalf("mode after remove = %v", st.Mode())
	}
}
