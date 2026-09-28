package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestKeepUserSetting(t *testing.T) {
	dir := t.TempDir()
	s := &Server{cfg: &Config{ClaudeDir: dir}}
	path := s.userSettingsPath()
	orig := "{\n  \"zeta\": 1,\n  \"model\": \"opus[1m]\",\n  \"hooks\": {\n    \"Stop\": []\n  },\n  \"s\": \"中文 \\u003c\"\n}\n"
	os.WriteFile(path, []byte(orig), 0o644)

	restore := s.keepUserSetting("model")
	// /model haiku 改了它，/effort low 加了一个键
	os.WriteFile(path, []byte("{\n  \"zeta\": 1,\n  \"model\": \"haiku\",\n  \"hooks\": {\n    \"Stop\": []\n  },\n  \"s\": \"中文 \\u003c\"\n}\n"), 0o644)
	if err := restore(); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(path); string(got) != orig {
		t.Fatalf("要一字不差地改回去:\n%s", got)
	}

	restoreEffort := s.keepUserSetting("effortLevel")
	os.WriteFile(path, []byte("{\n  \"zeta\": 1,\n  \"model\": \"opus[1m]\",\n  \"hooks\": {\n    \"Stop\": []\n  },\n  \"s\": \"中文 \\u003c\",\n  \"effortLevel\": \"low\"\n}\n"), 0o644)
	if err := restoreEffort(); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(path); string(got) != orig {
		t.Fatalf("原来没有的键要删掉:\n%s", got)
	}
	// 文件不在：什么也不做
	s2 := &Server{cfg: &Config{ClaudeDir: filepath.Join(dir, "nope")}}
	if err := s2.keepUserSetting("model")(); err != nil {
		t.Fatal(err)
	}
}
