package main

import (
	"image"
	"image/color"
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
	count := func(img *image.NRGBA, fg, bg color.NRGBA) (mark, base, clear int) {
		for y := 0; y < size; y++ {
			for x := 0; x < size; x++ {
				switch c := img.NRGBAAt(x, y); {
				case c.A == 0:
					clear++
				case c == fg:
					mark++
				case c == bg:
					base++
				}
			}
		}
		return
	}
	// 透明底：只有品牌色的标志，四个角和标志外面都是透明的
	img := drawIcon(size, claudeClay, false)
	mark, _, clear := count(img, claudeClay, color.NRGBA{})
	if mark < size*size/8 || mark > size*size/2 || clear < size*size/3 {
		t.Fatalf("透明底图标：标志 %d 透明 %d", mark, clear)
	}
	for _, p := range [][2]int{{0, 0}, {size - 1, 0}, {0, size - 1}, {size - 1, size - 1}} {
		if c := img.NRGBAAt(p[0], p[1]); c.A != 0 {
			t.Fatalf("角上 %v 应该是透明的：%v", p, c)
		}
	}
	// iOS 的：铺满底色，没有透明的，标志比透明底的小一圈
	full, base, clear := count(drawIcon(size, claudeClay, true), claudeClay, pageBg)
	if clear != 0 || full >= mark || base < size*size/3 {
		t.Fatalf("铺满的图标：标志 %d 底 %d 透明 %d", full, base, clear)
	}
	// 状态栏小图标：白色的形状，透明底
	if w, _, clear := count(drawIcon(size, white, false), white, color.NRGBA{}); w != mark || clear < size*size/3 {
		t.Fatalf("小图标：白 %d 透明 %d", w, clear)
	}
}
