// ane-bg-blur: real-time portrait segmentation and bokeh background blur
// running on Apple Silicon's Neural Engine (H16/H17) via VANE-compiled CNN.
package main

import (
	"flag"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"ane-apps/pkg/aneh16"
)

const (
	netH = 64
	netW = 64
)

func clamp01(v float32) float32 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

// Fast 3-pass separable box blur approximating a clean Gaussian bokeh blur.
func blurRGB(src []float32, w, h, radius int) []float32 {
	if radius < 1 {
		out := make([]float32, len(src))
		copy(out, src)
		return out
	}
	cur := make([]float32, len(src))
	copy(cur, src)
	tmp := make([]float32, len(src))
	win := float32(2*radius + 1)
	for pass := 0; pass < 3; pass++ {
		// Horizontal
		for y := 0; y < h; y++ {
			for c := 0; c < 3; c++ {
				acc := float32(0)
				for dx := -radius; dx <= radius; dx++ {
					x := dx
					if x < 0 {
						x = 0
					} else if x >= w {
						x = w - 1
					}
					acc += cur[(y*w+x)*3+c]
				}
				for x := 0; x < w; x++ {
					tmp[(y*w+x)*3+c] = acc / win
					xAdd := x + radius + 1
					if xAdd >= w {
						xAdd = w - 1
					}
					xSub := x - radius
					if xSub < 0 {
						xSub = 0
					}
					acc += cur[(y*w+xAdd)*3+c] - cur[(y*w+xSub)*3+c]
				}
			}
		}
		// Vertical
		for x := 0; x < w; x++ {
			for c := 0; c < 3; c++ {
				acc := float32(0)
				for dy := -radius; dy <= radius; dy++ {
					y := dy
					if y < 0 {
						y = 0
					} else if y >= h {
						y = h - 1
					}
					acc += tmp[(y*w+x)*3+c]
				}
				for y := 0; y < h; y++ {
					cur[(y*w+x)*3+c] = acc / win
					yAdd := y + radius + 1
					if yAdd >= h {
						yAdd = h - 1
					}
					ySub := y - radius
					if ySub < 0 {
						ySub = 0
					}
					acc += tmp[(yAdd*w+x)*3+c] - tmp[(ySub*w+x)*3+c]
				}
			}
		}
	}
	return cur
}

func main() {
	modelDir := flag.String("model", "/usr/local/share/ane-apps/bg-blur", "VANE-compiled H16 portrait segmentation model dir")
	radius := flag.Int("radius", 12, "background blur radius in pixels")
	matteOut := flag.String("matte-out", "", "optional path to write grayscale alpha matte PNG")
	bench := flag.Int("bench", 0, "if >0, run N extra ANE inference iterations and print average ANE time")
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage: ane-bg-blur [flags] <input.(png|jpg)> <output.(png|jpg)>\n\nFlags:\n")
		flag.PrintDefaults()
	}
	flag.Parse()
	if flag.NArg() != 2 {
		flag.Usage()
		os.Exit(2)
	}
	inPath, outPath := flag.Arg(0), flag.Arg(1)

	f, err := os.Open(inPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "open %s: %v\n", inPath, err)
		os.Exit(1)
	}
	img, format, err := image.Decode(f)
	f.Close()
	if err != nil {
		fmt.Fprintf(os.Stderr, "decode %s: %v\n", inPath, err)
		os.Exit(1)
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	rgb := make([]float32, w*h*3)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			r, g, bl, _ := img.At(b.Min.X+x, b.Min.Y+y).RGBA()
			o := (y*w + x) * 3
			rgb[o] = float32(r) / 65535.0
			rgb[o+1] = float32(g) / 65535.0
			rgb[o+2] = float32(bl) / 65535.0
		}
	}

	prog, err := aneh16.LoadDir(*modelDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "load ANE bg-blur: %v\n", err)
		os.Exit(1)
	}
	defer prog.Close()
	inIdx, outIdx := 0, 1
	for i := 0; i < prog.NumSurfs; i++ {
		if prog.Directions[i] == 1 {
			inIdx = i
		} else if prog.Directions[i] == 2 {
			outIdx = i
		}
	}
	inSurf, outSurf := prog.Surfaces[inIdx], prog.Surfaces[outIdx]
	row := aneh16.RowStrideBytes(netW)
	plane := netH * row

	// Downsample RGB + normalized (x, y) coords into 5x64x64 ANE surface
	for y := 0; y < netH; y++ {
		sy := (y*h + h/2) / netH
		if sy >= h {
			sy = h - 1
		}
		ny := float32(2.0*float64(y)/float64(netH-1) - 1.0)
		hy := aneh16.Float32ToHalf(ny)
		rOff := y * row
		for x := 0; x < netW; x++ {
			sx := (x*w + w/2) / netW
			if sx >= w {
				sx = w - 1
			}
			nx := float32(2.0*float64(x)/float64(netW-1) - 1.0)
			o := (sy*w + sx) * 3
			xo := rOff + x*2
			aneh16.PutHalf(inSurf, xo, aneh16.Float32ToHalf(rgb[o]))
			aneh16.PutHalf(inSurf, plane+xo, aneh16.Float32ToHalf(rgb[o+1]))
			aneh16.PutHalf(inSurf, 2*plane+xo, aneh16.Float32ToHalf(rgb[o+2]))
			aneh16.PutHalf(inSurf, 3*plane+xo, aneh16.Float32ToHalf(nx))
			aneh16.PutHalf(inSurf, 4*plane+xo, hy)
		}
	}

	t0 := time.Now()
	if err := prog.Exec(); err != nil {
		fmt.Fprintf(os.Stderr, "ANE exec: %v\n", err)
		os.Exit(1)
	}
	aneDur := time.Since(t0)

	if *bench > 0 {
		tb := time.Now()
		for i := 0; i < *bench; i++ {
			if err := prog.Exec(); err != nil {
				fmt.Fprintf(os.Stderr, "bench exec: %v\n", err)
				os.Exit(1)
			}
		}
		fmt.Printf("bench (%d runs): avg_ane=%.3f ms\n", *bench, float64(time.Since(tb).Microseconds())/1000.0/float64(*bench))
	}

	// Read 64x64 alpha matte
	matte64 := make([]float32, netH*netW)
	fgCount := 0
	for y := 0; y < netH; y++ {
		rOff := y * row
		for x := 0; x < netW; x++ {
			m := clamp01(aneh16.HalfToFloat32(aneh16.GetHalf(outSurf, rOff+x*2)))
			matte64[y*netW+x] = m
			if m >= 0.5 {
				fgCount++
			}
		}
	}

	// Blur background & composite with bilinearly upsampled smooth alpha matte
	blurred := blurRGB(rgb, w, h, *radius)
	dst := image.NewNRGBA(image.Rect(0, 0, w, h))
	var matteImg *image.Gray
	if *matteOut != "" {
		matteImg = image.NewGray(image.Rect(0, 0, w, h))
	}
	for y := 0; y < h; y++ {
		fy := float32(y) * float32(netH-1) / float32(max(h-1, 1))
		y0 := int(math.Floor(float64(fy)))
		y1 := min(y0+1, netH-1)
		dy := fy - float32(y0)
		for x := 0; x < w; x++ {
			fx := float32(x) * float32(netW-1) / float32(max(w-1, 1))
			x0 := int(math.Floor(float64(fx)))
			x1 := min(x0+1, netW-1)
			dx := fx - float32(x0)
			a := matte64[y0*netW+x0]*(1-dx)*(1-dy) +
				matte64[y0*netW+x1]*dx*(1-dy) +
				matte64[y1*netW+x0]*(1-dx)*dy +
				matte64[y1*netW+x1]*dx*dy
			a = clamp01(a)
			o := (y*w + x) * 3
			r := rgb[o]*a + blurred[o]*(1-a)
			g := rgb[o+1]*a + blurred[o+1]*(1-a)
			bl := rgb[o+2]*a + blurred[o+2]*(1-a)
			dst.SetNRGBA(x, y, color.NRGBA{
				R: uint8(clamp01(r)*255 + 0.5),
				G: uint8(clamp01(g)*255 + 0.5),
				B: uint8(clamp01(bl)*255 + 0.5),
				A: 255,
			})
			if matteImg != nil {
				matteImg.SetGray(x, y, color.Gray{Y: uint8(a*255 + 0.5)})
			}
		}
	}

	of, err := os.Create(outPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "create %s: %v\n", outPath, err)
		os.Exit(1)
	}
	defer of.Close()
	if ext := strings.ToLower(filepath.Ext(outPath)); ext == ".jpg" || ext == ".jpeg" {
		err = jpeg.Encode(of, dst, &jpeg.Options{Quality: 95})
	} else {
		err = png.Encode(of, dst)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "encode %s: %v\n", outPath, err)
		os.Exit(1)
	}
	if matteImg != nil {
		if mf, err := os.Create(*matteOut); err == nil {
			png.Encode(mf, matteImg)
			mf.Close()
		}
	}
	fmt.Printf("ane-bg-blur: %dx%d (%s) | chip=H%d in_place=%v | fg_coverage=%.1f%% ane=%.3f ms -> %s\n",
		w, h, format, prog.ChipFamily, prog.InPlace, 100.0*float64(fgCount)/float64(netH*netW),
		float64(aneDur.Microseconds())/1000.0, outPath)
}
