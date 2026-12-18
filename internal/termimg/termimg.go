// Package termimg renders Go images in terminals using the Kitty graphics
// protocol, iTerm2 inline images (OSC 1337), Sixel, or truecolor Unicode
// half-blocks as a universal fallback.
package termimg

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"strings"
)

// Mode selects how facial portraits are rendered in the terminal.
type Mode string

const (
	ModeAuto   Mode = "auto"
	ModeKitty  Mode = "kitty"
	ModeITerm  Mode = "iterm"
	ModeSixel  Mode = "sixel"
	ModeBlocks Mode = "blocks"
	ModeOff    Mode = "off"
)

var cycleOrder = []Mode{ModeKitty, ModeITerm, ModeSixel, ModeBlocks, ModeOff}

// Next returns the next concrete rendering mode after m.
func (m Mode) Next() Mode {
	for i, v := range cycleOrder {
		if v == m {
			return cycleOrder[(i+1)%len(cycleOrder)]
		}
	}
	return ModeBlocks
}

// ParseMode parses a CLI image mode string.
func ParseMode(s string) (Mode, error) {
	switch Mode(strings.ToLower(strings.TrimSpace(s))) {
	case "", ModeAuto:
		return Detect(), nil
	case ModeKitty:
		return ModeKitty, nil
	case ModeITerm:
		return ModeITerm, nil
	case ModeSixel:
		return ModeSixel, nil
	case ModeBlocks:
		return ModeBlocks, nil
	case ModeOff:
		return ModeOff, nil
	default:
		return ModeBlocks, fmt.Errorf("unknown image mode %q (want auto, kitty, iterm, sixel, blocks, off)", s)
	}
}

// Detect inspects terminal environment variables and picks the best graphics mode.
func Detect() Mode {
	term := strings.ToLower(os.Getenv("TERM"))
	prog := strings.ToLower(os.Getenv("TERM_PROGRAM"))
	lcTerm := strings.ToLower(os.Getenv("LC_TERMINAL"))

	if os.Getenv("KITTY_WINDOW_ID") != "" || term == "xterm-kitty" || prog == "ghostty" || prog == "wezterm" {
		return ModeKitty
	}
	if prog == "iterm.app" || lcTerm == "iterm2" {
		return ModeITerm
	}
	if strings.HasPrefix(term, "foot") || os.Getenv("KONSOLE_VERSION") != "" || os.Getenv("MLTERM") != "" {
		return ModeSixel
	}
	return ModeBlocks
}

// IsOverlay reports whether m renders via cursor-positioned terminal graphics
// outside normal cell text.
func (m Mode) IsOverlay() bool {
	return m == ModeKitty || m == ModeITerm || m == ModeSixel
}

// ClearOverlay returns the Kitty escape sequence to delete placed graphics
// (ignored by terminals that do not implement the Kitty protocol).
func ClearOverlay() string {
	return "\x1b_Ga=d,d=A,q=2\x1b\\"
}

// Resize scales src to w×h using bilinear interpolation (preserving aspect ratio
// with center-crop if needed via CropResize).
func Resize(src image.Image, w, h int) *image.NRGBA {
	if w <= 0 || h <= 0 {
		return image.NewNRGBA(image.Rect(0, 0, 1, 1))
	}
	sb := src.Bounds()
	sw, sh := sb.Dx(), sb.Dy()
	dst := image.NewNRGBA(image.Rect(0, 0, w, h))
	if sw <= 0 || sh <= 0 {
		return dst
	}
	for y := range h {
		sy := (float64(y)+0.5)*float64(sh)/float64(h) - 0.5
		y0 := int(sy)
		if y0 < 0 {
			y0 = 0
		}
		y1 := min(y0+1, sh-1)
		fy := sy - float64(y0)
		if fy < 0 {
			fy = 0
		}
		for x := range w {
			sx := (float64(x)+0.5)*float64(sw)/float64(w) - 0.5
			x0 := int(sx)
			if x0 < 0 {
				x0 = 0
			}
			x1 := min(x0+1, sw-1)
			fx := sx - float64(x0)
			if fx < 0 {
				fx = 0
			}
			c00 := color.NRGBAModel.Convert(src.At(sb.Min.X+x0, sb.Min.Y+y0)).(color.NRGBA)
			c10 := color.NRGBAModel.Convert(src.At(sb.Min.X+x1, sb.Min.Y+y0)).(color.NRGBA)
			c01 := color.NRGBAModel.Convert(src.At(sb.Min.X+x0, sb.Min.Y+y1)).(color.NRGBA)
			c11 := color.NRGBAModel.Convert(src.At(sb.Min.X+x1, sb.Min.Y+y1)).(color.NRGBA)
			blend := func(a, b, c, d uint8) uint8 {
				top := float64(a)*(1-fx) + float64(b)*fx
				bot := float64(c)*(1-fx) + float64(d)*fx
				v := top*(1-fy) + bot*fy
				if v < 0 {
					return 0
				}
				if v > 255 {
					return 255
				}
				return uint8(v + 0.5)
			}
			dst.SetNRGBA(x, y, color.NRGBA{
				R: blend(c00.R, c10.R, c01.R, c11.R),
				G: blend(c00.G, c10.G, c01.G, c11.G),
				B: blend(c00.B, c10.B, c01.B, c11.B),
				A: 255,
			})
		}
	}
	return dst
}

// RenderBlocks renders img as cols×rows Unicode half-block cells ('▀') using
// 24-bit ANSI foreground/background colors (2 vertical pixels per cell).
func RenderBlocks(img image.Image, cols, rows int) string {
	scaled := Resize(img, cols, rows*2)
	var b strings.Builder
	for r := range rows {
		for c := range cols {
			top := scaled.NRGBAAt(c, r*2)
			bot := scaled.NRGBAAt(c, r*2+1)
			fmt.Fprintf(&b, "\x1b[38;2;%d;%d;%dm\x1b[48;2;%d;%d;%dm▀",
				top.R, top.G, top.B, bot.R, bot.G, bot.B)
		}
		b.WriteString("\x1b[0m")
		if r < rows-1 {
			b.WriteByte('\n')
		}
	}
	return b.String()
}

// RenderOverlay emits a cursor-saved/restored graphics sequence at 1-based (row, col).
func RenderOverlay(mode Mode, img image.Image, row, col, cols, rows int) string {
	if img == nil || row < 1 || col < 1 {
		return ""
	}
	switch mode {
	case ModeKitty:
		return renderKitty(img, row, col, cols, rows)
	case ModeITerm:
		return renderITerm(img, row, col, cols, rows)
	case ModeSixel:
		return renderSixel(img, row, col, cols, rows)
	default:
		return ""
	}
}

func encodePNG(img image.Image, maxW, maxH int) ([]byte, error) {
	scaled := Resize(img, maxW, maxH)
	var buf bytes.Buffer
	if err := png.Encode(&buf, scaled); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func renderKitty(img image.Image, row, col, cols, rows int) string {
	data, err := encodePNG(img, cols*12, rows*24)
	if err != nil {
		return ""
	}
	b64 := base64.StdEncoding.EncodeToString(data)
	var out strings.Builder
	fmt.Fprintf(&out, "\x1b[s\x1b[%d;%dH", row, col)
	const chunkSize = 4096
	for i := 0; i < len(b64); i += chunkSize {
		end := min(i+chunkSize, len(b64))
		more := 0
		if end < len(b64) {
			more = 1
		}
		if i == 0 {
			fmt.Fprintf(&out, "\x1b_Ga=T,f=100,i=1,c=%d,r=%d,C=1,q=2,m=%d;%s\x1b\\", cols, rows, more, b64[i:end])
		} else {
			fmt.Fprintf(&out, "\x1b_Gm=%d,q=2;%s\x1b\\", more, b64[i:end])
		}
	}
	out.WriteString("\x1b[u")
	return out.String()
}

func renderITerm(img image.Image, row, col, cols, rows int) string {
	data, err := encodePNG(img, cols*12, rows*24)
	if err != nil {
		return ""
	}
	b64 := base64.StdEncoding.EncodeToString(data)
	return fmt.Sprintf("\x1b[s\x1b[%d;%dH\x1b]1337;File=inline=1;width=%d;height=%d;preserveAspectRatio=1:%s\x07\x1b[u",
		row, col, cols, rows, b64)
}

func renderSixel(img image.Image, row, col, cols, rows int) string {
	w, h := cols*8, rows*16
	scaled := Resize(img, w, h)
	var out strings.Builder
	fmt.Fprintf(&out, "\x1b[s\x1b[%d;%dH\x1bP0;1q\"1;1;%d;%d", row, col, w, h)

	// Define 6x6x6 color cube (216 colors).
	for idx := range 216 {
		r := (idx / 36) * 20
		g := ((idx / 6) % 6) * 20
		b := (idx % 6) * 20
		fmt.Fprintf(&out, "#%d;2;%d;%d;%d", idx, r, g, b)
	}

	quant := func(c color.NRGBA) int {
		r := int(c.R) * 5 / 255
		g := int(c.G) * 5 / 255
		b := int(c.B) * 5 / 255
		return r*36 + g*6 + b
	}

	for band := 0; band < h; band += 6 {
		var used [216]bool
		for dy := range min(6, h-band) {
			for x := range w {
				used[quant(scaled.NRGBAAt(x, band+dy))] = true
			}
		}
		firstColor := true
		for idx := range 216 {
			if !used[idx] {
				continue
			}
			if !firstColor {
				out.WriteByte('$')
			}
			firstColor = false
			fmt.Fprintf(&out, "#%d", idx)
			for x := range w {
				var bits byte
				for dy := range min(6, h-band) {
					if quant(scaled.NRGBAAt(x, band+dy)) == idx {
						bits |= 1 << dy
					}
				}
				out.WriteByte('?' + bits)
			}
		}
		if band+6 < h {
			out.WriteByte('-')
		}
	}
	out.WriteString("\x1b\\\x1b[u")
	return out.String()
}
