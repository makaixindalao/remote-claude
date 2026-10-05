package main

import (
	"os"
	"strings"
	"testing"
)

func TestClaudeMark(t *testing.T) {
	// 和网页那边画的是同一条路径
	ts, err := os.ReadFile("ui/src/lib/claude-logo.ts")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(ts), "'"+claudeMark+"'") {
		t.Fatal("icons.go 的 claudeMark 和 ui/src/lib/claude-logo.ts 里的路径不一样了")
	}

	// 一条闭合的轮廓，都在 24×24 的画布里
	edges := flattenPath(claudeMark)
	if len(edges) < 100 {
		t.Fatalf("只拆出 %d 条边", len(edges))
	}
	for i, e := range edges {
		next := edges[(i+1)%len(edges)]
		if e[2] != next[0] || e[3] != next[1] {
			t.Fatalf("第 %d 条边没接上下一条：%v → %v", i, e, next)
		}
		for _, v := range e {
			if v < -0.01 || v > 24.01 {
				t.Fatalf("第 %d 条边跑出画布了：%v", i, e)
			}
		}
	}

	// 数字连着写、相对 / 绝对命令、曲线
	sq := flattenPath("M1 1h2v2H1Zm4-.5.5.5-.5.5Z")
	if len(sq) != 7 || sq[3] != [4]float64{1, 3, 1, 1} || sq[4] != [4]float64{5, 0.5, 5.5, 1} || sq[6] != [4]float64{5, 1.5, 5, 0.5} {
		t.Fatalf("flattenPath = %v", sq)
	}
	if c := flattenPath("M0 0c0 1 1 2 2 2Z"); len(c) != 9 || c[7] != [4]float64{c[6][2], c[6][3], 2, 2} {
		t.Fatalf("曲线 = %v", c)
	}
}

func TestDrawIcon(t *testing.T) {
	const size = 96
	count := func(badge, full bool) (white, bg, clear int) {
		img := drawIcon(size, badge, full)
		for y := 0; y < size; y++ {
			for x := 0; x < size; x++ {
				switch c := img.NRGBAAt(x, y); {
				case c.A == 0:
					clear++
				case c.A == 255 && c.R == 255 && c.G == 255 && c.B == 255:
					white++
				case c.A == 255 && c.R == 0xb7 && c.G == 0x52 && c.B == 0x2f:
					bg++
				}
			}
		}
		return
	}
	// 圆角方块：四个角是透明的，标志占一小半，剩下的是底色
	white, bg, clear := count(false, false)
	if clear == 0 || clear > size*size/20 || white < size*size/12 || white > size*size/3 || bg < size*size/3 {
		t.Fatalf("圆角图标：白 %d 底 %d 透明 %d", white, bg, clear)
	}
	if c := drawIcon(size, false, false).NRGBAAt(0, 0); c.A != 0 {
		t.Fatalf("角上应该是透明的：%v", c)
	}
	// iOS 的：铺满，没有透明的
	if _, _, clear := count(false, true); clear != 0 {
		t.Fatalf("铺满的图标不该有透明像素：%d", clear)
	}
	// 状态栏小图标：只有白色的形状，没有底
	white, bg, clear = count(true, false)
	if bg != 0 || white < size*size/8 || clear < size*size/3 {
		t.Fatalf("小图标：白 %d 底 %d 透明 %d", white, bg, clear)
	}
}
