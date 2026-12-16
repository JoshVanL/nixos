package main

import "strings"

// With nothing left that needs the user, the Inbox of the interactive
// list shows an animal crossing the screen, and then another. Plain ASCII,
// which every terminal font has.

// animal is one of them: two drawings that alternate as it moves, of the
// same height, and whether it is drawn facing left (and so walks that way).
type animal struct {
	frames [2]string
	left   bool
}

var animals = []animal{
	{frames: [2]string{`
        o
     o
 ><(((('>`, `
      o
        o
 =<(((('>`}},
	{left: true, frames: [2]string{`
   __
 <(o )___
  ( ._> /
   '---'`, `
   __
 <(o )___
  ( .-> /
   '-'-'`}},
	{frames: [2]string{`

 (\_/)
 (o.o)
 (")(")`, `
 (\_/)
 (^.^)
 (")(")
`}},
	{frames: [2]string{`
   .--.   o o
  ( @  )__|/
 '~~~~~~~~~'`, `
   .--.  o  o
  (  @ )__\|
 '~~~~~~~~~'`}},
	{left: true, frames: [2]string{`
   __      _
 o'')}____//
  '_/      )
  (_(_/-(_/`, `
   __      _
 o'')}____//
  '_/      )
   \_\_ -\_\`}},
	{frames: [2]string{`
 (\/)  (\/)
   \ oo /
  ~(____)~`, `
 (||)  (||)
   \ oo /
  -(____)-`}},
	{frames: [2]string{`
  \   /
   \o/>
`, `

  --o-->
  /   \`}},
	{frames: [2]string{`
    .-""-.   _
  _/_/__\_\_/o\
   U      U '-'`, `
    .-""-.   _
  _/_/__\_\_/o\
    U    U  '-'`}},
	{left: true, frames: [2]string{`
  /\_/\
 ( o.o )___
  > ^ <    )~
  (_)--(_)-'`, `
  /\_/\
 ( -.- )___
  > ^ <    )
   (_)-(_)-'~`}},
}

// animalHeight is the lines an animal takes, whichever it is, so that the
// list below it does not move.
var animalHeight = func() int {
	h := 0
	for _, a := range animals {
		for _, f := range a.frames {
			h = max(h, len(strings.Split(strings.TrimPrefix(f, "\n"), "\n")))
		}
	}
	return h
}()

// animalAt is which animal makes the nth crossing: picked by chance from
// the seed, and never the one that crossed just before it.
func animalAt(n int, seed uint64) int {
	at := -1
	for i := 0; i <= n; i++ {
		// A step of a mixing generator: well spread from any seed.
		z := seed + uint64(i+1)*0x9e3779b97f4a7c15
		z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
		z = (z ^ (z >> 27)) * 0x94d049bb133111eb
		z ^= z >> 31
		if at < 0 {
			at = int(z % uint64(len(animals)))
			continue
		}
		// One of the others.
		at = (at + 1 + int(z%uint64(len(animals)-1))) % len(animals)
	}
	return at
}

// animalLines draws the animal of the moment in a field of the given
// width: step counts the moves made since the list was opened. Each one
// crosses once, from one edge and out at the other, then another comes,
// picked by chance (seed).
func animalLines(step, width int, seed uint64) []string {
	out := make([]string, animalHeight)
	if width < 20 || step < 0 {
		return out
	}
	wide := 0
	for _, a := range animals {
		for _, f := range a.frames {
			for _, l := range strings.Split(f, "\n") {
				wide = max(wide, len(l))
			}
		}
	}
	cross := width + wide
	a := animals[animalAt(step/cross, seed)]
	x := step%cross - wide // from just off the left edge to just off the right
	if a.left {
		x = width - step%cross
	}
	lines := strings.Split(strings.TrimPrefix(a.frames[(step/3)%2], "\n"), "\n")
	// Standing on the same ground, whatever its height.
	for i, l := range lines {
		row := []byte(strings.Repeat(" ", width))
		for j := 0; j < len(l); j++ {
			if at := x + j; at >= 0 && at < width && l[j] != ' ' {
				row[at] = l[j]
			}
		}
		out[animalHeight-len(lines)+i] = strings.TrimRight(string(row), " ")
	}
	return out
}

// animalStart is the step at which the first animal is whole in the field.
var animalStart = func() int {
	wide := 0
	for _, a := range animals {
		for _, f := range a.frames {
			for _, l := range strings.Split(f, "\n") {
				wide = max(wide, len(l))
			}
		}
	}
	return wide + 2
}()
