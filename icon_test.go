//go:build !headless

package main

import (
	"bytes"
	"image"
	"image/png"
	"testing"
)

// TestMakeIconPixels 校验内嵌 SVG 渲染出的托盘图标：ICO 容器可解、四角透明、中心为青色系。
func TestMakeIconPixels(t *testing.T) {
	data := makeIcon()
	if len(data) == 0 {
		t.Fatal("makeIcon 返回空")
	}
	// ICO 容器：6 字节 ICONDIR + 16 字节 ICONDIRENTRY，其后为内嵌 PNG 数据
	const pngOffset = 6 + 16
	if len(data) <= pngOffset {
		t.Fatalf("ICO 数据过短: %d", len(data))
	}
	img, err := png.Decode(bytes.NewReader(data[pngOffset:]))
	if err != nil {
		t.Fatalf("解码 ICO 内嵌 PNG 失败: %v", err)
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w != h {
		t.Fatalf("图标应为正方形，实际 %dx%d", w, h)
	}

	// 四角应透明（SVG 圆角外为透明）
	for _, p := range []image.Point{
		{b.Min.X + 2, b.Min.Y + 2},
		{b.Max.X - 3, b.Min.Y + 2},
		{b.Min.X + 2, b.Max.Y - 3},
		{b.Max.X - 3, b.Max.Y - 3},
	} {
		_, _, _, a := img.At(p.X, p.Y).RGBA()
		if a != 0 {
			t.Fatalf("期望四角透明，但 (%d,%d) alpha=%d", p.X, p.Y, a)
		}
	}

	// 中心应为青色系（SVG 中央胶囊 #08979C：b>g>r）
	cx, cy := (b.Min.X+b.Max.X)/2, (b.Min.Y+b.Max.Y)/2
	r, g, bl, a := img.At(cx, cy).RGBA()
	if a == 0 {
		t.Fatal("中心不应透明")
	}
	if r >= g || g >= bl {
		t.Fatalf("中心应为青色系(b>g>r)，实际 r=%d g=%d b=%d", r, g, bl)
	}
}
