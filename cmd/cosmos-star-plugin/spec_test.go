package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const goodAgent = `---
name: code-reviewer
description: Read-only reviewer
tools: [cosmos.agent_list]
workspace: /work/proj
---
You review code.
`

func TestParseAgentSpec_DefaultsAndBody(t *testing.T) {
	s, err := ParseAgentSpec([]byte(goodAgent))
	if err != nil {
		t.Fatal(err)
	}
	if s.Sandbox != SandboxReadonly || s.MaxTurns != 20 || s.TimeoutSeconds != 600 || s.Instructions != "You review code." {
		t.Fatalf("defaults wrong: %+v", s)
	}
	crlf := strings.ReplaceAll(goodAgent, "\n", "\r\n")
	if s2, err := ParseAgentSpec([]byte(crlf)); err != nil || s2.Name != "code-reviewer" {
		t.Fatalf("CRLF/BOM-free files must parse: %v", err)
	}
	if s3, err := ParseAgentSpec([]byte("\xef\xbb\xbf" + goodAgent)); err != nil || s3.Name != "code-reviewer" {
		t.Fatalf("UTF-8 BOM must be tolerated: %v", err)
	}
}

func TestParseAgentSpec_Rejections(t *testing.T) {
	mk := func(front string) []byte { return []byte("---\n" + front + "\n---\nbody") }
	cases := map[string][]byte{
		"no frontmatter":     []byte("just text"),
		"unterminated":       []byte("---\nname: a\n"),
		"bad yaml":           mk("name: [unclosed"),
		"uppercase name":     mk("name: Bad\ndescription: d"),
		"path-like name":     mk("name: ../evil\ndescription: d"),
		"overlong name":      mk("name: " + strings.Repeat("a", 41) + "\ndescription: d"),
		"missing desc":       mk("name: ok"),
		"bad sandbox":        mk("name: ok\ndescription: d\nsandbox: root"),
		"max_turns too big":  mk("name: ok\ndescription: d\nmax_turns: 101"),
		"negative timeout":   mk("name: ok\ndescription: d\ntimeout_seconds: -1"),
		"timeout too big":    mk("name: ok\ndescription: d\ntimeout_seconds: 3601"),
		"un-namespaced tool": mk("name: ok\ndescription: d\ntools: [rm]"),
		"relative workspace": mk("name: ok\ndescription: d\nworkspace: rel/dir"),
	}
	for name, data := range cases {
		if _, err := ParseAgentSpec(data); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func TestLoadAgents_SkipsInvalidAndDuplicates(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("a.md", goodAgent)
	write("b-dup.md", goodAgent) // same name as a.md
	write("c-bad.md", "no frontmatter")
	write("notes.txt", "ignored")
	_ = os.Mkdir(filepath.Join(dir, "sub.md"), 0o700)

	agents, skipped := LoadAgents(dir)
	if len(agents) != 1 || agents["code-reviewer"].Name == "" {
		t.Fatalf("expected exactly the first valid agent, got %v", agents)
	}
	if len(skipped) != 2 {
		t.Fatalf("expected duplicate + invalid skipped, got %+v", skipped)
	}

	if a, s := LoadAgents(filepath.Join(dir, "missing")); len(a) != 0 || len(s) != 0 {
		t.Fatalf("missing dir must be a quiet no-op, got %v %v", a, s)
	}
	if a, _ := LoadAgents(""); len(a) != 0 {
		t.Fatal("empty dir config must load nothing")
	}
}
