package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// TUI 里的 /model、/effort 除了换这个会话的，还会顺手存成「以后新会话的默认值」（写进 ~/.claude/settings.json）。
// 网页对话里切一下只该影响这个对话，所以切完把那一项改回原样（keepUserSetting）。
// 只动那一个键，别的键和顺序、缩进都不变：claude 自己也在读写这个文件，用户也可能手改过。

func (s *Server) userSettingsPath() string { return filepath.Join(s.cfg.ClaudeDir, "settings.json") }

// /model 写 model，/effort 写 modelSettings.<模型>.effortLevel；两个一起记、一起改回去：
// TUI 写文件时是把它内存里的整份设置写下去，刚改回去的那一项可能又被它上一次的值盖掉
var switchKeys = []string{"model", "modelSettings"}

// settingsGuard：网页上连着切了好几下（模型、effort，可能是好几个对话）时，都以第一下之前的值为准，
// 别把中间 TUI 刚写进去的临时值当成原样
type settingsGuard struct {
	mu      sync.Mutex
	gen     int
	restore []func() error
}

// begin 在打 /model、/effort 之前调；返回的函数在命令做完后调，过一会儿把默认值改回去
func (g *settingsGuard) begin(s *Server) func() {
	g.mu.Lock()
	if g.restore == nil {
		for _, k := range switchKeys {
			g.restore = append(g.restore, s.keepUserSetting(k))
		}
	}
	g.gen++
	gen, restore := g.gen, g.restore
	g.mu.Unlock()
	run := func() {
		for _, r := range restore {
			if err := r(); err != nil {
				log.Printf("改回 settings.json 失败: %v", err)
			}
		}
	}
	return func() {
		go func() {
			// 等 TUI 写完文件再改；隔一会儿再改一次：TUI 看到文件变了才会更新内存里那份，
			// 在那之前它再写一次（比如紧接着的 /effort）就又把临时值写回去了
			time.Sleep(600 * time.Millisecond)
			run()
			time.Sleep(3 * time.Second)
			run()
			g.mu.Lock()
			if g.gen == gen {
				g.restore = nil
			}
			g.mu.Unlock()
		}()
	}
}

// keepUserSetting 记下 key 现在的值，返回的函数把它改回去（原来没有就删掉）
func (s *Server) keepUserSetting(key string) func() error {
	path := s.userSettingsPath()
	orig, had, err := readSettingKey(path, key)
	if err != nil {
		return func() error { return nil } // 读不了就不管（文件不在、格式不对）
	}
	return func() error {
		now, has, err := readSettingKey(path, key)
		if err != nil {
			return err
		}
		if has == had && bytes.Equal(now, orig) {
			return nil
		}
		return writeSettingKey(path, key, orig, had)
	}
}

type objEntry struct {
	key string
	val json.RawMessage
}

// readObject 按原顺序读出顶层对象的键值
func readObject(data []byte) ([]objEntry, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return nil, errors.New("不是 JSON 对象")
	}
	var out []objEntry
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return nil, err
		}
		k, _ := t.(string)
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, err
		}
		out = append(out, objEntry{k, v})
	}
	return out, nil
}

func readSettingKey(path, key string) (json.RawMessage, bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, false, err
	}
	obj, err := readObject(data)
	if err != nil {
		return nil, false, err
	}
	for _, e := range obj {
		if e.key == key {
			return e.val, true, nil
		}
	}
	return nil, false, nil
}

// writeSettingKey 只改一个键（keep=false 就删掉它），按 claude 的格式（两格缩进）写回去
func writeSettingKey(path, key string, val json.RawMessage, keep bool) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	obj, err := readObject(data)
	if err != nil {
		return err
	}
	var next []objEntry
	found := false
	for _, e := range obj {
		if e.key == key {
			found = true
			if keep {
				next = append(next, objEntry{key, val})
			}
			continue
		}
		next = append(next, e)
	}
	if !found && keep {
		next = append(next, objEntry{key, val})
	}
	var compact bytes.Buffer
	compact.WriteByte('{')
	for i, e := range next {
		if i > 0 {
			compact.WriteByte(',')
		}
		k, _ := json.Marshal(e.key)
		compact.Write(k)
		compact.WriteByte(':')
		compact.Write(e.val)
	}
	compact.WriteByte('}')
	var out bytes.Buffer
	if err := json.Indent(&out, compact.Bytes(), "", "  "); err != nil {
		return err
	}
	out.WriteByte('\n')
	fi, err := os.Stat(path)
	if err != nil {
		return err
	}
	tmp := path + ".rcweb-tmp"
	if err := os.WriteFile(tmp, out.Bytes(), fi.Mode().Perm()); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
