// Package aneh16 provides a zero-dependency Linux accel/ane ABI v3 runtime
// for executing VANE-compiled H16/H17 HWX programs with in-place mmap surfaces.
package aneh16

import (
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"unsafe"
)

const (
	ABIV3   = 3
	ChipH16 = 16
	ChipH17 = 17

	cmdGetCaps = 0x00
	cmdH16Load = 0x07
	cmdH16Exec = 0x08

	secGeneric        uint32 = 1
	secOperation      uint32 = 2
	secProcedure      uint32 = 3
	secTextProperties uint32 = 4

	maxSurfaces = 4
	execInPlace = uint32(1 << 0)
	pageSize16K = 0x4000

	iocWrite       = 1
	iocRead        = 2
	iocRW          = iocRead | iocWrite
	drmIoctlBase   = 'd'
	drmCommandBase = 0x40
)

func drmIOC(dir, nr, size uintptr) uintptr {
	return (dir << 30) | (size << 16) | (drmIoctlBase << 8) | (drmCommandBase + nr)
}

type getCapsArgs struct {
	Flags       uint32
	Size        uint32
	ABIVersion  uint32
	ChipFamily  uint32
	SectionSize uint32
	BindSize    uint32
	ExecIOSize  uint32
	Pad         uint32
}

type h16Section struct {
	Kind    uint32
	Size    uint32
	DataPtr uint64
}

type h16LoadArgs struct {
	HwxPtr           uint64
	HwxSize          uint64
	SectionsPtr      uint64
	SectionCount     uint32
	Flags            uint32
	SurfaceCount     uint32
	Pad              uint32
	SurfaceSize      [maxSurfaces]uint64
	SurfaceDirection [maxSurfaces]uint32
}

type h16Buffer struct {
	Ptr  uint64
	Size uint64
}

type h16ExecArgs struct {
	BuffersPtr uint64
	Count      uint32
	Flags      uint32
}

var (
	ioctlGetCaps = drmIOC(iocRW, cmdGetCaps, unsafe.Sizeof(getCapsArgs{}))
	ioctlH16Load = drmIOC(iocRW, cmdH16Load, unsafe.Sizeof(h16LoadArgs{}))
	ioctlH16Exec = drmIOC(iocWrite, cmdH16Exec, unsafe.Sizeof(h16ExecArgs{}))
)

// RowStrideBytes returns the 64-byte-aligned fp16 row stride in bytes for width W.
func RowStrideBytes(w int) int {
	b := w * 2
	return (b + 63) &^ 63
}

// SurfaceBytes returns the total fp16 surface byte size for shape (C, H, W).
func SurfaceBytes(c, h, w int) int {
	return c * h * RowStrideBytes(w)
}

// Program holds a loaded VANE H16/H17 ANE program and its mapped I/O surfaces.
type Program struct {
	fd         int
	ChipFamily uint32
	NumSurfs   int
	Sizes      []uint64
	Directions []uint32 // 0=in, 1=out
	InPlace    bool
	Surfaces   [][]byte // mapped or heap buffers, len == NumSurfs
	mapped     bool
}

// LoadDir opens /dev/accel/accel*, loads program.hwx (or model.hwx) and the
// four host-built H16 load sections from dir, and maps surfaces for zero-copy
// in-place execution when supported by the kernel driver.
func LoadDir(dir string) (*Program, error) {
	hwxPath := filepath.Join(dir, "program.hwx")
	if _, err := os.Stat(hwxPath); err != nil {
		hwxPath = filepath.Join(dir, "model.hwx")
	}
	hwx, err := os.ReadFile(hwxPath)
	if err != nil {
		return nil, fmt.Errorf("read hwx: %w", err)
	}
	secNames := []struct {
		kind uint32
		name string
	}{
		{secGeneric, "generic.bin"},
		{secOperation, "operation.bin"},
		{secProcedure, "procedure.bin"},
		{secTextProperties, "text-properties.bin"},
	}
	secData := make([][]byte, 4)
	var secs [4]h16Section
	for i, s := range secNames {
		b, err := os.ReadFile(filepath.Join(dir, s.name))
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", s.name, err)
		}
		secData[i] = b
		secs[i] = h16Section{
			Kind:    s.kind,
			Size:    uint32(len(b)),
			DataPtr: uint64(uintptr(unsafe.Pointer(&b[0]))),
		}
	}

	paths, _ := filepath.Glob("/dev/accel/accel*")
	fd := -1
	var chip uint32
	for _, p := range paths {
		f, err := syscall.Open(p, syscall.O_RDWR|syscall.O_CLOEXEC, 0)
		if err != nil {
			continue
		}
		var caps getCapsArgs
		_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(f), ioctlGetCaps, uintptr(unsafe.Pointer(&caps)))
		if errno == 0 && caps.ABIVersion == ABIV3 && (caps.ChipFamily == ChipH16 || caps.ChipFamily == ChipH17) {
			fd = f
			chip = caps.ChipFamily
			break
		}
		syscall.Close(f)
	}
	if fd < 0 {
		return nil, fmt.Errorf("no Linux accel/ane ABI v3 H16/H17 device found under /dev/accel/accel*")
	}

	load := h16LoadArgs{
		HwxPtr:       uint64(uintptr(unsafe.Pointer(&hwx[0]))),
		HwxSize:      uint64(len(hwx)),
		SectionsPtr:  uint64(uintptr(unsafe.Pointer(&secs[0]))),
		SectionCount: 4,
	}
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), ioctlH16Load, uintptr(unsafe.Pointer(&load)))
	runtime.KeepAlive(hwx)
	runtime.KeepAlive(secData)
	runtime.KeepAlive(&secs)
	if errno != 0 {
		syscall.Close(fd)
		return nil, fmt.Errorf("ANE_IOCTL_H16_LOAD failed: %w", errno)
	}

	n := int(load.SurfaceCount)
	prog := &Program{
		fd:         fd,
		ChipFamily: chip,
		NumSurfs:   n,
		Sizes:      make([]uint64, n),
		Directions: make([]uint32, n),
		Surfaces:   make([][]byte, n),
	}
	for i := 0; i < n; i++ {
		prog.Sizes[i] = load.SurfaceSize[i]
		prog.Directions[i] = load.SurfaceDirection[i]
	}

	// Try mmap zero-copy in-place execution first (dir 1 = input RW, dir 2 = output RO)
	pageSize := uint64(os.Getpagesize())
	if pageSize < pageSize16K {
		pageSize = pageSize16K
	}
	allMapped := true
	for i := 0; i < n; i++ {
		mapLen := int((prog.Sizes[i] + pageSize - 1) &^ (pageSize - 1))
		if mapLen == 0 {
			mapLen = int(pageSize)
		}
		prot := syscall.PROT_READ | syscall.PROT_WRITE
		if prog.Directions[i] == 2 {
			prot = syscall.PROT_READ
		}
		off := int64(i+1) << 32
		b, err := syscall.Mmap(fd, off, mapLen, prot, syscall.MAP_SHARED)
		if err != nil {
			allMapped = false
			for j := 0; j < i; j++ {
				syscall.Munmap(prog.Surfaces[j])
				prog.Surfaces[j] = nil
			}
			break
		}
		prog.Surfaces[i] = b
	}
	if allMapped {
		prog.InPlace = true
		prog.mapped = true
	} else {
		for i := 0; i < n; i++ {
			prog.Surfaces[i] = make([]byte, prog.Sizes[i])
		}
	}
	return prog, nil
}

// Exec runs one synchronous inference on the ANE hardware.
func (p *Program) Exec() error {
	if p.InPlace {
		exec := h16ExecArgs{Count: uint32(p.NumSurfs), Flags: execInPlace}
		_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(p.fd), ioctlH16Exec, uintptr(unsafe.Pointer(&exec)))
		if errno != 0 {
			return fmt.Errorf("ANE_IOCTL_H16_EXEC (in-place): %w", errno)
		}
		return nil
	}
	var bufs [maxSurfaces]h16Buffer
	for i := 0; i < p.NumSurfs; i++ {
		bufs[i] = h16Buffer{
			Ptr:  uint64(uintptr(unsafe.Pointer(&p.Surfaces[i][0]))),
			Size: p.Sizes[i],
		}
	}
	exec := h16ExecArgs{
		BuffersPtr: uint64(uintptr(unsafe.Pointer(&bufs[0]))),
		Count:      uint32(p.NumSurfs),
	}
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(p.fd), ioctlH16Exec, uintptr(unsafe.Pointer(&exec)))
	runtime.KeepAlive(&bufs)
	if errno != 0 {
		return fmt.Errorf("ANE_IOCTL_H16_EXEC: %w", errno)
	}
	return nil
}

// Close releases mapped surfaces and closes the accel/ane file descriptor.
func (p *Program) Close() {
	if p == nil {
		return
	}
	if p.mapped {
		for i := range p.Surfaces {
			if p.Surfaces[i] != nil {
				syscall.Munmap(p.Surfaces[i])
				p.Surfaces[i] = nil
			}
		}
	}
	if p.fd >= 0 {
		syscall.Close(p.fd)
		p.fd = -1
	}
}

// Float32ToHalf converts IEEE-754 float32 to binary16 (round-to-nearest-even).
func Float32ToHalf(f float32) uint16 {
	bits := math.Float32bits(f)
	sign := uint16((bits >> 16) & 0x8000)
	exp := int((bits >> 23) & 0xff) - 127
	mant := bits & 0x007fffff
	if exp == 128 {
		if mant != 0 {
			return sign | 0x7e00
		}
		return sign | 0x7c00
	}
	if exp > 15 {
		return sign | 0x7bff
	}
	if exp < -14 {
		if exp < -24 {
			return sign
		}
		mant |= 0x00800000
		shift := uint(-14 - exp)
		half := uint16(mant >> (shift + 13))
		rem := mant & ((1 << (shift + 13)) - 1)
		mid := uint32(1) << (shift + 12)
		if rem > mid || (rem == mid && (half&1) != 0) {
			half++
		}
		return sign | half
	}
	hexp := uint16((exp + 15) << 10)
	hmant := uint16(mant >> 13)
	rem := mant & 0x1fff
	if rem > 0x1000 || (rem == 0x1000 && (hmant&1) != 0) {
		hmant++
		if hmant == 0x400 {
			hmant = 0
			hexp += 0x400
			if hexp >= 0x7c00 {
				return sign | 0x7bff
			}
		}
	}
	return sign | hexp | hmant
}

// HalfToFloat32 converts IEEE-754 binary16 to float32.
func HalfToFloat32(h uint16) float32 {
	sign := uint32(h>>15) << 31
	exp := uint32((h >> 10) & 0x1f)
	mant := uint32(h & 0x3ff)
	switch exp {
	case 0:
		if mant == 0 {
			return math.Float32frombits(sign)
		}
		exp = 127 - 14
		for (mant & 0x400) == 0 {
			mant <<= 1
			exp--
		}
		mant &= 0x3ff
		return math.Float32frombits(sign | (exp << 23) | (mant << 13))
	case 31:
		return math.Float32frombits(sign | 0x7f800000 | (mant << 13))
	default:
		return math.Float32frombits(sign | ((exp + (127 - 15)) << 23) | (mant << 13))
	}
}

// PutHalf writes a little-endian uint16 half into buf at byte offset off.
func PutHalf(buf []byte, off int, h uint16) {
	binary.LittleEndian.PutUint16(buf[off:off+2], h)
}

// GetHalf reads a little-endian uint16 half from buf at byte offset off.
func GetHalf(buf []byte, off int) uint16 {
	return binary.LittleEndian.Uint16(buf[off : off+2])
}
