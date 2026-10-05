package main

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"math"
	"net/http"
	"sort"
	"strconv"
	"sync"
)

// 应用图标的 PNG：通知里的图标（安卓不认 SVG）、加到主屏幕的图标（iOS 只认 PNG）、安卓状态栏的小图标。
// 和侧栏的标志（components/logo.tsx）是同一个图形：陶土色圆角方块里白色的 Claude 标志。第一次要的时候画一遍，缓存起来

// claudeMark 是 Claude 官方标志的路径（viewBox 0 0 24 24），和 ui/src/lib/claude-logo.ts 里的是同一条
// （TestClaudeMark 盯着两边一致）
const claudeMark = "m4.7144 15.9555 4.7174-2.6471.079-.2307-.079-.1275h-.2307l-.7893-.0486-2.6956-.0729-2.3375-.0971-2.2646-.1214-.5707-.1215-.5343-.7042.0546-.3522.4797-.3218.686.0608 1.5179.1032 2.2767.1578 1.6514.0972 2.4468.255h.3886l.0546-.1579-.1336-.0971-.1032-.0972L6.973 9.8356l-2.55-1.6879-1.3356-.9714-.7225-.4918-.3643-.4614-.1578-1.0078.6557-.7225.8803.0607.2246.0607.8925.686 1.9064 1.4754 2.4893 1.8336.3643.3035.1457-.1032.0182-.0728-.164-.2733-1.3539-2.4467-1.445-2.4893-.6435-1.032-.17-.6194c-.0607-.255-.1032-.4674-.1032-.7285L6.287.1335 6.6997 0l.9957.1336.419.3642.6192 1.4147 1.0018 2.2282 1.5543 3.0296.4553.8985.2429.8318.091.255h.1579v-.1457l.1275-1.706.2368-2.0947.2307-2.6957.0789-.7589.3764-.9107.7468-.4918.5828.2793.4797.686-.0668.4433-.2853 1.8517-.5586 2.9021-.3643 1.9429h.2125l.2429-.2429.9835-1.3053 1.6514-2.0643.7286-.8196.85-.9046.5464-.4311h1.0321l.759 1.1293-.34 1.1657-1.0625 1.3478-.8804 1.1414-1.2628 1.7-.7893 1.36.0729.1093.1882-.0183 2.8535-.607 1.5421-.2794 1.8396-.3157.8318.3886.091.3946-.3278.8075-1.967.4857-2.3072.4614-3.4364.8136-.0425.0304.0486.0607 1.5482.1457.6618.0364h1.621l3.0175.2247.7892.522.4736.6376-.079.4857-1.2142.6193-1.6393-.3886-3.825-.9107-1.3113-.3279h-.1822v.1093l1.0929 1.0686 2.0035 1.8092 2.5075 2.3314.1275.5768-.3218.4554-.34-.0486-2.2039-1.6575-.85-.7468-1.9246-1.621h-.1275v.17l.4432.6496 2.3436 3.5214.1214 1.0807-.17.3521-.6071.2125-.6679-.1214-1.3721-1.9246L14.38 17.959l-1.1414-1.9428-.1397.079-.674 7.2552-.3156.3703-.7286.2793-.6071-.4614-.3218-.7468.3218-1.4753.3886-1.9246.3157-1.53.2853-1.9004.17-.6314-.0121-.0425-.1397.0182-1.4328 1.9672-2.1796 2.9446-1.7243 1.8456-.4128.164-.7164-.3704.0667-.6618.4008-.5889 2.386-3.0357 1.4389-1.882.929-1.0868-.0062-.1579h-.0546l-6.3385 4.1164-1.1293.1457-.4857-.4554.0608-.7467.2307-.2429 1.9064-1.3114Z"

// 标志在 32×32 设计稿里的位置：缩到 21、居中（网页那边是 claude-logo.ts 的 LOGO_MARK_TRANSFORM，同一组数）；
// 状态栏小图标没有底，标志撑到 28
const (
	markAt, markScale   = 5.5, 21.0 / 24
	badgeAt, badgeScale = 2.0, 28.0 / 24
)

var markEdges = sync.OnceValue(func() [][4]float64 { return flattenPath(claudeMark) })

var iconSizes = map[string]struct {
	size  int
	badge bool // 状态栏小图标：只要形状，白色、透明底
	full  bool // 不要圆角（iOS 自己会切圆角）
}{
	"/icon-192.png":         {size: 192},
	"/icon-512.png":         {size: 512},
	"/apple-touch-icon.png": {size: 180, full: true},
	"/badge-96.png":         {size: 96, badge: true},
}

var iconCache sync.Map

func handleIcon(w http.ResponseWriter, r *http.Request) {
	spec, ok := iconSizes[r.URL.Path]
	if !ok {
		http.NotFound(w, r)
		return
	}
	data, ok := iconCache.Load(r.URL.Path)
	if !ok {
		var buf bytes.Buffer
		_ = png.Encode(&buf, drawIcon(spec.size, spec.badge, spec.full))
		data, _ = iconCache.LoadOrStore(r.URL.Path, buf.Bytes())
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	_, _ = w.Write(data.([]byte))
}

// drawIcon 按 32×32 的设计稿画：圆角 7 的陶土色方块，中间白色的标志。
// 每个像素取 4×4 个采样点算覆盖率，边缘是抗锯齿的；标志按行求它的轮廓和这一行的交点，从左往右数绕数
func drawIcon(size int, badge, full bool) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, size, size))
	bg := color.NRGBA{0xb7, 0x52, 0x2f, 0xff}
	scale := 32 / float64(size)
	at, ms := markAt, markScale
	if badge {
		at, ms = badgeAt, badgeScale
	}
	edges := markEdges()
	const n = 4
	inBox, inMark := make([]int, size), make([]int, size)
	var row []crossing
	for py := 0; py < size; py++ {
		clear(inBox)
		clear(inMark)
		for sy := 0; sy < n; sy++ {
			y := (float64(py) + (float64(sy)+0.5)/n) * scale
			row = crossings(edges, (y-at)/ms, row)
			k, wind := 0, 0
			for px := 0; px < size; px++ {
				for sx := 0; sx < n; sx++ {
					x := (float64(px) + (float64(sx)+0.5)/n) * scale
					if full || inRoundRect(x, y, 32, 7) {
						inBox[px]++
					}
					for mx := (x - at) / ms; k < len(row) && row[k].x <= mx; k++ {
						wind += row[k].dir
					}
					if wind != 0 {
						inMark[px]++
					}
				}
			}
		}
		for px := 0; px < size; px++ {
			box, mark := float64(inBox[px])/(n*n), float64(inMark[px])/(n*n)
			if badge {
				img.SetNRGBA(px, py, color.NRGBA{0xff, 0xff, 0xff, uint8(mark * 255)})
				continue
			}
			// 白色的标志叠在陶土色底上；底的边缘按覆盖率透明
			img.SetNRGBA(px, py, color.NRGBA{
				R: uint8(float64(bg.R)*(1-mark) + 255*mark),
				G: uint8(float64(bg.G)*(1-mark) + 255*mark),
				B: uint8(float64(bg.B)*(1-mark) + 255*mark),
				A: uint8(box * 255),
			})
		}
	}
	return img
}

func inRoundRect(x, y, size, r float64) bool {
	cx := math.Max(r, math.Min(size-r, x))
	cy := math.Max(r, math.Min(size-r, y))
	return (x-cx)*(x-cx)+(y-cy)*(y-cy) <= r*r
}

// crossing 是轮廓和一条水平线的一个交点：dir 是那条边往下（+1）还是往上（-1）走
type crossing struct {
	x   float64
	dir int
}

// crossings 求 y 这一行上的交点，按 x 排好。从左往右把 dir 加起来就是绕数，不是 0 就在图形里面（SVG 默认的 nonzero）
func crossings(edges [][4]float64, y float64, out []crossing) []crossing {
	out = out[:0]
	for _, e := range edges {
		if (e[1] <= y) == (e[3] <= y) {
			continue
		}
		dir := 1
		if e[3] < e[1] {
			dir = -1
		}
		out = append(out, crossing{e[0] + (y-e[1])/(e[3]-e[1])*(e[2]-e[0]), dir})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].x < out[j].x })
	return out
}

// flattenPath 把 SVG 路径拆成一条条边 {x0, y0, x1, y1}。只认标志用到的命令：M L H V C Z（大小写都行），
// 曲线每段切 8 份；数字可以连着写（"-.23.079" 是两个数）
func flattenPath(d string) [][4]float64 {
	var edges [][4]float64
	var x, y, sx, sy float64 // 当前点、这条子路径的起点
	line := func(nx, ny float64) {
		edges = append(edges, [4]float64{x, y, nx, ny})
		x, y = nx, ny
	}
	i := 0
	skip := func() {
		for i < len(d) && (d[i] == ' ' || d[i] == ',') {
			i++
		}
	}
	num := func() float64 {
		skip()
		j, dot := i, false
		if j < len(d) && (d[j] == '-' || d[j] == '+') {
			j++
		}
		for ; j < len(d); j++ {
			if d[j] == '.' && !dot {
				dot = true
			} else if d[j] < '0' || d[j] > '9' {
				break
			}
		}
		v, _ := strconv.ParseFloat(d[i:j], 64)
		i = max(j, i+1) // 认不出来也往前走，免得原地打转
		return v
	}
	var cmd byte
	for skip(); i < len(d); skip() {
		if c := d[i] | 0x20; c >= 'a' && c <= 'z' {
			cmd = d[i]
			i++
			if c == 'z' {
				line(sx, sy)
				continue
			}
		}
		var ox, oy float64 // 小写命令是相对当前点的
		if cmd >= 'a' {
			ox, oy = x, y
		}
		switch cmd | 0x20 {
		case 'm':
			x, y = ox+num(), oy+num()
			sx, sy = x, y
			cmd -= 'm' - 'l' // 后面接着的坐标当 lineto
		case 'l':
			nx, ny := ox+num(), oy+num()
			line(nx, ny)
		case 'h':
			line(ox+num(), y)
		case 'v':
			line(x, oy+num())
		case 'c':
			x1, y1, x2, y2, x3, y3 := ox+num(), oy+num(), ox+num(), oy+num(), ox+num(), oy+num()
			x0, y0 := x, y
			for k := 1; k <= 8; k++ {
				t := float64(k) / 8
				a, b, c, e := (1-t)*(1-t)*(1-t), 3*(1-t)*(1-t)*t, 3*(1-t)*t*t, t*t*t
				line(a*x0+b*x1+c*x2+e*x3, a*y0+b*y1+c*y2+e*y3)
			}
		default:
			return edges
		}
	}
	return edges
}
