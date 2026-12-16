// Draws the app icon: two opposite arrows on a rounded square.
package main

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/png"
	"log"
	"math"
	"os"
)

// covered reports whether a point of the 1024x1024 design belongs to the tile or an arrow.
func covered(x, y float64) (tile, arrow bool) {
	dx := math.Max(math.Abs(x-512)-(412-190), 0)
	dy := math.Max(math.Abs(y-512)-(412-190), 0)
	tile = math.Hypot(dx, dy) <= 190
	right := func(x, y, cy float64) bool {
		if x >= 270 && x <= 590 && math.Abs(y-cy) <= 46 {
			return true
		}
		return x >= 570 && x <= 770 && math.Abs(y-cy) <= (770-x)*0.62
	}
	arrow = right(x, y, 392) || right(1024-x, y, 632)
	return
}

func draw(size int) []byte {
	img := image.NewNRGBA(image.Rect(0, 0, size, size))
	const n = 4 // samples per pixel side, for smooth edges
	for py := range size {
		for px := range size {
			var r, g, b, hits float64
			for i := range n * n {
				x := (float64(px) + (float64(i%n)+0.5)/n) * 1024 / float64(size)
				y := (float64(py) + (float64(i/n)+0.5)/n) * 1024 / float64(size)
				tile, arrow := covered(x, y)
				if !tile {
					continue
				}
				hits++
				if arrow {
					r, g, b = r+255, g+255, b+255
				} else {
					k := (y - 100) / 824
					r, g, b = r+124-60*k, g+135-65*k, b+245-55*k
				}
			}
			if hits > 0 {
				img.SetNRGBA(px, py, color.NRGBA{uint8(r / hits), uint8(g / hits), uint8(b / hits), uint8(hits * 255 / (n * n))})
			}
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		log.Fatal(err)
	}
	return buf.Bytes()
}

func write(name string, data []byte) {
	if err := os.WriteFile(name, data, 0o644); err != nil {
		log.Fatal(err)
	}
}

func main() {
	write("assets/icon.png", draw(1024))

	// An .ico file is a small directory followed by PNG images.
	sizes := []int{16, 32, 48, 256}
	var head, body bytes.Buffer
	binary.Write(&head, binary.LittleEndian, []uint16{0, 1, uint16(len(sizes))})
	offset := 6 + 16*len(sizes)
	for _, s := range sizes {
		data := draw(s)
		head.Write([]byte{byte(s), byte(s), 0, 0}) // 256 is written as 0
		binary.Write(&head, binary.LittleEndian, []uint16{1, 32})
		binary.Write(&head, binary.LittleEndian, []uint32{uint32(len(data)), uint32(offset + body.Len())})
		body.Write(data)
	}
	write("assets/icon.ico", append(head.Bytes(), body.Bytes()...))
}
