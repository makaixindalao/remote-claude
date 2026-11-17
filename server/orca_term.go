package main

import (
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// orcaPTY：网页终端接到 Orca 的终端上（见 orca.go）。Orca 的本地接口没有实时输出
// （实时的那条要像手机一样配对、加密），这里每 250ms 抓一次屏，变了就整屏重画；页面上打的字原样写进去。
// 所以没有颜色，大小跟着 Orca 窗口（页面上改不了）：比页面宽的行截掉，比页面高的只画最下面那部分（输入框在那儿）
type orcaPTY struct {
	s     *Server
	name  string
	rows  atomic.Int32
	dirty atomic.Bool // 下一帧整屏重画（打了字、页面改了大小；这两个在另一个 goroutine 里）

	done    chan struct{}
	once    sync.Once
	tick    *time.Ticker
	last    string
	pending []byte
	first   bool
}

const orcaPTYPoll = 250 * time.Millisecond

func (s *Server) newOrcaPTY(name string, rows int) *orcaPTY {
	p := &orcaPTY{s: s, name: name, done: make(chan struct{}), tick: time.NewTicker(orcaPTYPoll), first: true}
	p.rows.Store(int32(rows))
	return p
}

func (p *orcaPTY) resize(cols, rows int) {
	if p.rows.Swap(int32(rows)) != int32(rows) {
		p.dirty.Store(true)
	}
}

func (p *orcaPTY) Read(b []byte) (int, error) {
	for len(p.pending) == 0 {
		if !p.first {
			select {
			case <-p.done:
				return 0, io.EOF
			case <-p.tick.C:
			}
		}
		p.first = false
		if p.dirty.Swap(false) {
			p.last = ""
		}
		t, ok := p.s.orca.term(p.name)
		if !ok {
			return 0, io.EOF // 终端没了（Orca 里关掉了、程序退出了）
		}
		screen, err := p.s.orca.screen(t)
		if err != nil || screen == p.last {
			continue
		}
		p.last = screen
		p.pending = orcaFrame(screen, int(p.rows.Load()))
	}
	n := copy(b, p.pending)
	p.pending = p.pending[n:]
	return n, nil
}

// orcaFrame：把一屏文字画成一帧：回左上角、每行画完清到行尾、最后清掉下面剩的。
// 关掉自动换行（长行截掉，不会把下面的行挤下去），打开括号粘贴（页面上粘贴多行不会变成一行行回车：claude、shell 都认它）
func orcaFrame(screen string, rows int) []byte {
	lines := strings.Split(strings.TrimRight(screen, "\n"), "\n")
	if rows > 0 && len(lines) > rows {
		lines = lines[len(lines)-rows:]
	}
	var b strings.Builder
	b.WriteString("\x1b[?7l\x1b[?2004h\x1b[?25l\x1b[H")
	for i, l := range lines {
		if i > 0 {
			b.WriteString("\r\n")
		}
		b.WriteString(l)
		b.WriteString("\x1b[K")
	}
	b.WriteString("\x1b[J")
	return []byte(b.String())
}

func (p *orcaPTY) Write(b []byte) (int, error) {
	t, ok := p.s.orca.term(p.name)
	if !ok {
		return 0, io.EOF
	}
	if err := p.s.orca.write(t, string(b)); err != nil {
		return 0, err
	}
	p.dirty.Store(true) // 打了字：下一个 tick 重画
	return len(b), nil
}

func (p *orcaPTY) Close() error {
	p.once.Do(func() {
		close(p.done)
		p.tick.Stop()
	})
	return nil
}
