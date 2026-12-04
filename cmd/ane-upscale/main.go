// ane-upscale: 2x neural image super-resolution running natively on Apple
// Silicon's Neural Engine (H16/H17) via VANE-compiled Anime4K v3.2 CNN x2.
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
	tileSize = 256
	halo     = 8 // 4 layers of 3x3 conv => receptive field radius 4, halo=8 gives zero seams
	coreSize = tileSize - 2*halo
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

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func main() {
	modelDir := flag.String("model", "/usr/local/share/ane-apps/upscale-2x", "directory containing VANE-compiled H16 program.hwx and sections")
	strength := flag.Float64("strength", 1.0, "CNN residual blend strength (0.0=bilinear, 1.0=full Anime4K x2)")
	quality := flag.Int("quality", 95, "JPEG output quality (1..100)")
	bench := flag.Int("bench", 0, "if >0, run N extra timed iterations over the image and print stats")
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage: ane-upscale [flags] <input.(png|jpg)> <output.(png|jpg)>\n\nFlags:\n")
		flag.PrintDefaults()
	}
	flag.Parse()
	if flag.NArg() != 2 {
		flag.Usage()
		os.Exit(2)
	}
	inPath := flag.Arg(0)
	outPath := flag.Arg(1)

	// Load input image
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
	bounds := img.Bounds()
	w, h := bounds.Dx(), bounds.Dy()

	// Convert input to flat float32 RGB in [0, 1] and precompute u8->fp16 LUT
	var u8ToHalf [256]uint16
	for i := 0; i < 256; i++ {
		u8ToHalf[i] = aneh16.Float32ToHalf(float32(i) / 255.0)
	}
	rgb := make([]uint8, w*h*3)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			r, g, b, _ := img.At(bounds.Min.X+x, bounds.Min.Y+y).RGBA()
			off := (y*w + x) * 3
			rgb[off] = uint8(r >> 8)
			rgb[off+1] = uint8(g >> 8)
			rgb[off+2] = uint8(b >> 8)
		}
	}

	// Load VANE H16 ANE program
	prog, err := aneh16.LoadDir(*modelDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "load ANE model (%s): %v\n", *modelDir, err)
		os.Exit(1)
	}
	defer prog.Close()

	// Find input (dir=1) and output (dir=2) surfaces
	inIdx, outIdx := 0, 1
	for i := 0; i < prog.NumSurfs; i++ {
		if prog.Directions[i] == 1 {
			inIdx = i
		} else if prog.Directions[i] == 2 {
			outIdx = i
		}
	}
	inSurf := prog.Surfaces[inIdx]
	outSurf := prog.Surfaces[outIdx]
	rowBytes := aneh16.RowStrideBytes(tileSize)
	planeBytes := tileSize * rowBytes

	// Zero channel 3 once (unused padding channel)
	clear(inSurf[3*planeBytes : 4*planeBytes])

	outW, outH := w*2, h*2
	dst := image.NewNRGBA(image.Rect(0, 0, outW, outH))
	str := float32(*strength)

	sampleBilinear := func(fx, fy float32) (float32, float32, float32) {
		x0 := int(math.Floor(float64(fx)))
		y0 := int(math.Floor(float64(fy)))
		dx := fx - float32(x0)
		dy := fy - float32(y0)
		x1 := clampInt(x0+1, 0, w-1)
		y1 := clampInt(y0+1, 0, h-1)
		x0 = clampInt(x0, 0, w-1)
		y0 = clampInt(y0, 0, h-1)
		o00 := (y0*w + x0) * 3
		o10 := (y0*w + x1) * 3
		o01 := (y1*w + x0) * 3
		o11 := (y1*w + x1) * 3
		w00 := (1 - dx) * (1 - dy)
		w10 := dx * (1 - dy)
		w01 := (1 - dx) * dy
		w11 := dx * dy
		r := (float32(rgb[o00])*w00 + float32(rgb[o10])*w10 + float32(rgb[o01])*w01 + float32(rgb[o11])*w11) / 255.0
		g := (float32(rgb[o00+1])*w00 + float32(rgb[o10+1])*w10 + float32(rgb[o01+1])*w01 + float32(rgb[o11+1])*w11) / 255.0
		b := (float32(rgb[o00+2])*w00 + float32(rgb[o10+2])*w10 + float32(rgb[o01+2])*w01 + float32(rgb[o11+2])*w11) / 255.0
		return r, g, b
	}

	runUpscale := func() (aneTime time.Duration, tiles int, err error) {
		for ty := 0; ty < h; ty += coreSize {
			for tx := 0; tx < w; tx += coreSize {
				tiles++
				// Fill 256x256 input tile with edge-clamped halo
				for y := 0; y < tileSize; y++ {
					sy := clampInt(ty+y-halo, 0, h-1)
					rowOff := y * rowBytes
					srcRow := sy * w
					for x := 0; x < tileSize; x++ {
						sx := clampInt(tx+x-halo, 0, w-1)
						p := (srcRow + sx) * 3
						xo := rowOff + x*2
						aneh16.PutHalf(inSurf, xo, u8ToHalf[rgb[p]])
						aneh16.PutHalf(inSurf, planeBytes+xo, u8ToHalf[rgb[p+1]])
						aneh16.PutHalf(inSurf, 2*planeBytes+xo, u8ToHalf[rgb[p+2]])
					}
				}

				t0 := time.Now()
				if err := prog.Exec(); err != nil {
					return aneTime, tiles, err
				}
				aneTime += time.Since(t0)

				// Write core region (2x depth-to-space residual + bilinear base)
				yEnd := coreSize
				if ty+yEnd > h {
					yEnd = h - ty
				}
				xEnd := coreSize
				if tx+xEnd > w {
					xEnd = w - tx
				}
				for cy := 0; cy < yEnd; cy++ {
					iy := cy + halo
					sy := ty + cy
					rowOff := iy * rowBytes
					for cx := 0; cx < xEnd; cx++ {
						ix := cx + halo
						sx := tx + cx
						xo := rowOff + ix*2
						// 4 subpixel residuals: [0]=(0,0), [1]=(1,0), [2]=(0,1), [3]=(1,1)
						r00 := aneh16.HalfToFloat32(aneh16.GetHalf(outSurf, xo)) * str
						r01 := aneh16.HalfToFloat32(aneh16.GetHalf(outSurf, planeBytes+xo)) * str
						r10 := aneh16.HalfToFloat32(aneh16.GetHalf(outSurf, 2*planeBytes+xo)) * str
						r11 := aneh16.HalfToFloat32(aneh16.GetHalf(outSurf, 3*planeBytes+xo)) * str
						res := [4]float32{r00, r01, r10, r11}
						for subY := 0; subY < 2; subY++ {
							dy := sy*2 + subY
							fy := (float32(dy)+0.5)*0.5 - 0.5
							for subX := 0; subX < 2; subX++ {
								dx := sx*2 + subX
								fx := (float32(dx)+0.5)*0.5 - 0.5
								br, bg, bb := sampleBilinear(fx, fy)
								delta := res[subY*2+subX]
								dst.SetNRGBA(dx, dy, color.NRGBA{
									R: uint8(clamp01(br+delta)*255.0 + 0.5),
									G: uint8(clamp01(bg+delta)*255.0 + 0.5),
									B: uint8(clamp01(bb+delta)*255.0 + 0.5),
									A: 255,
								})
							}
						}
					}
				}
			}
		}
		return aneTime, tiles, nil
	}

	tStart := time.Now()
	aneDur, tiles, err := runUpscale()
	totalDur := time.Since(tStart)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ANE exec failed: %v\n", err)
		os.Exit(1)
	}

	if *bench > 0 {
		var sumANE, sumTot time.Duration
		for i := 0; i < *bench; i++ {
			ts := time.Now()
			ad, _, err := runUpscale()
			if err != nil {
				fmt.Fprintf(os.Stderr, "bench iter %d failed: %v\n", i, err)
				os.Exit(1)
			}
			sumANE += ad
			sumTot += time.Since(ts)
		}
		fmt.Printf("bench (%d runs): avg_ane=%.2f ms, avg_total=%.2f ms\n",
			*bench,
			float64(sumANE.Microseconds())/1000.0/float64(*bench),
			float64(sumTot.Microseconds())/1000.0/float64(*bench))
	}

	// Save output
	of, err := os.Create(outPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "create %s: %v\n", outPath, err)
		os.Exit(1)
	}
	defer of.Close()
	ext := strings.ToLower(filepath.Ext(outPath))
	if ext == ".jpg" || ext == ".jpeg" {
		err = jpeg.Encode(of, dst, &jpeg.Options{Quality: *quality})
	} else {
		err = png.Encode(of, dst)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "encode %s: %v\n", outPath, err)
		os.Exit(1)
	}
	fmt.Printf("ane-upscale: %dx%d (%s) -> %dx%d | chip=H%d in_place=%v | tiles=%d ane=%.2f ms total=%.2f ms -> %s\n",
		w, h, format, outW, outH, prog.ChipFamily, prog.InPlace, tiles,
		float64(aneDur.Microseconds())/1000.0, float64(totalDur.Microseconds())/1000.0, outPath)
}
