package main

// A small QR code writer, enough for the short browser-mode address: byte mode,
// error correction level L, versions 1 to 5 (a single block each).

import (
	"errors"
	"fmt"
	"strings"
)

var qrSizes = []struct{ data, check int }{{19, 7}, {34, 10}, {55, 15}, {80, 20}, {108, 26}}

func gfMul(x, y byte) byte {
	z := 0
	for i := 7; i >= 0; i-- {
		z = (z << 1) ^ ((z >> 7) * 0x11d)
		z ^= int((y>>i)&1) * int(x)
	}
	return byte(z)
}

// reedSolomon returns n error correction bytes for data.
func reedSolomon(data []byte, n int) []byte {
	gen := make([]byte, n)
	gen[n-1] = 1
	root := byte(1)
	for range n {
		for j := range gen {
			gen[j] = gfMul(gen[j], root)
			if j+1 < n {
				gen[j] ^= gen[j+1]
			}
		}
		root = gfMul(root, 2)
	}
	rem := make([]byte, n)
	for _, b := range data {
		f := b ^ rem[0]
		copy(rem, rem[1:])
		rem[n-1] = 0
		for j := range rem {
			rem[j] ^= gfMul(gen[j], f)
		}
	}
	return rem
}

// qrMatrix returns the dark squares of the code for text.
func qrMatrix(text string) ([][]bool, error) {
	version := 0
	for i, s := range qrSizes {
		if len(text)+2 <= s.data {
			version = i + 1
			break
		}
	}
	if version == 0 {
		return nil, errors.New("text too long for a QR code")
	}
	info := qrSizes[version-1]

	var bits []byte
	put := func(v, n int) {
		for i := n - 1; i >= 0; i-- {
			bits = append(bits, byte(v>>i)&1)
		}
	}
	put(4, 4) // byte mode
	put(len(text), 8)
	for _, b := range []byte(text) {
		put(int(b), 8)
	}
	put(0, min(4, info.data*8-len(bits)))
	for len(bits)%8 != 0 {
		put(0, 1)
	}
	for pad := 0xec; len(bits) < info.data*8; pad ^= 0xec ^ 0x11 {
		put(pad, 8)
	}
	words := make([]byte, info.data)
	for i, b := range bits {
		words[i/8] |= b << (7 - i%8)
	}
	words = append(words, reedSolomon(words, info.check)...)

	size := 17 + 4*version
	dark, fixed := make([][]bool, size), make([][]bool, size)
	for i := range dark {
		dark[i], fixed[i] = make([]bool, size), make([]bool, size)
	}
	set := func(x, y int, on bool) {
		if x >= 0 && y >= 0 && x < size && y < size {
			dark[y][x], fixed[y][x] = on, true
		}
	}
	for i := range size { // timing lines
		set(6, i, i%2 == 0)
		set(i, 6, i%2 == 0)
	}
	for _, c := range [][2]int{{3, 3}, {size - 4, 3}, {3, size - 4}} { // corner finders
		for dy := -4; dy <= 4; dy++ {
			for dx := -4; dx <= 4; dx++ {
				d := max(dx, -dx, dy, -dy)
				set(c[0]+dx, c[1]+dy, d != 2 && d != 4)
			}
		}
	}
	if version > 1 { // alignment square
		for dy := -2; dy <= 2; dy++ {
			for dx := -2; dx <= 2; dx++ {
				set(size-7+dx, size-7+dy, max(dx, -dx, dy, -dy) != 1)
			}
		}
	}
	// Format information: level L with mask 0.
	format := 1 << 3
	rem := format
	for range 10 {
		rem = (rem << 1) ^ ((rem >> 9) * 0x537)
	}
	format = (format<<10 | rem) ^ 0x5412
	bit := func(i int) bool { return format>>i&1 != 0 }
	for i := 0; i <= 5; i++ {
		set(8, i, bit(i))
	}
	set(8, 7, bit(6))
	set(8, 8, bit(7))
	set(7, 8, bit(8))
	for i := 9; i < 15; i++ {
		set(14-i, 8, bit(i))
	}
	for i := 0; i < 8; i++ {
		set(size-1-i, 8, bit(i))
	}
	for i := 8; i < 15; i++ {
		set(8, size-15+i, bit(i))
	}
	set(8, size-8, true)

	// Data goes in two-column strips, zigzagging upwards and downwards.
	i := 0
	for right := size - 1; right >= 1; right -= 2 {
		if right == 6 {
			right = 5
		}
		for v := range size {
			for j := range 2 {
				x, y := right-j, v
				if (right+1)&2 == 0 {
					y = size - 1 - v
				}
				if fixed[y][x] {
					continue
				}
				on := false
				if i < len(words)*8 {
					on = words[i/8]>>(7-i%8)&1 != 0
					i++
				}
				dark[y][x] = on != ((x+y)%2 == 0) // mask 0
			}
		}
	}
	return dark, nil
}

func qrSVG(text string) (string, error) {
	m, err := qrMatrix(text)
	if err != nil {
		return "", err
	}
	var path strings.Builder
	for y, row := range m {
		for x, on := range row {
			if on {
				fmt.Fprintf(&path, "M%d %dh1v1h-1z", x+4, y+4)
			}
		}
	}
	n := len(m) + 8
	return fmt.Sprintf(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 %d %d" width="%d" height="%d" shape-rendering="crispEdges"><rect width="%d" height="%d" fill="#fff"/><path d="%s"/></svg>`,
		n, n, n*8, n*8, n, n, path.String()), nil
}
