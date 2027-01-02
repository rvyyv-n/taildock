package tray

// Rasterize the logo at tray scale. StatusNotifier uses network-order ARGB.
func icon(status string) []byte {
	const size = 32
	color := uint32(0xffa2acbd)
	switch status {
	case connected:
		color = 0xff49df98
	case login, reconnecting:
		color = 0xffffbf52
	}
	pixels := make([]byte, 0, size*size*4)
	for y := 1; y < size*2; y += 2 {
		for x := 1; x < size*2; x += 2 {
			dx, dy := x-32, y-32
			radius := dx*dx + min(dy, 0)*min(dy, 0)
			cornerX, cornerY := max(0, max(x-50, 14-x)), max(0, max(y-50, 14-y))
			c := uint32(0xff14161b)
			switch {
			case cornerX*cornerX+cornerY*cornerY > 196:
				c = 0
			case dx*dx+(dy-13)*(dy-13) <= 64:
				c = color
			case radius >= 100 && radius <= 400 && y <= 49:
				c = 0xffffffff
			}
			pixels = append(pixels, byte(c>>24), byte(c>>16), byte(c>>8), byte(c))
		}
	}
	return pixels
}
