package main

import (
	"encoding/json"
	"fmt"
	"html/template"
	"math"
	"math/rand/v2"
	"strconv"
	"strings"
)

// The look of the phone's pages, from the redesign (the keys phone.theme,
// phone.textSize, phone.bottomBar and phone.animals). With none of them
// set the page is the one it was, to the byte: every rule here is added
// after today's, under a class on the page that only a key puts there.

// palette is a theme's colours: the page's variables, what is written on
// a filled button or a note, and the tints behind the pills.
type palette struct {
	bg, card, line, fg, dim           string
	red, yellow, green, blue, purple  string
	on                                string // text on a filled button or a note
	pillR, pillY, pillG, pillB, pillM string
	strong                            string // the grey of large text, with more contrast
}

// phonePalettes are the themes other than today's. Beige and black are
// the designer's: background, text, grey, the action colour (blue here)
// and the stuck colour (red here) with its tint. The rest are the same
// hues deepened or lightened until text in them reads on the background.
var phonePalettes = map[string]palette{
	"beige": {
		bg: "#efe6d2", card: "#f7f1e3", line: "#d8cdb4", fg: "#1c1c1c", dim: "#6b6457",
		red: "#a8235a", yellow: "#7a5200", green: "#2f6b1f", blue: "#0e6b72", purple: "#7a2e8a",
		on:    "#ffffff",
		pillR: "#f7e1e8", pillY: "#f1e2b3", pillG: "#dde8c6", pillB: "#d2e6e5", pillM: "#ead8ee",
		strong: "#4f4a40",
	},
	"black": {
		bg: "#1c1c1c", card: "#262626", line: "#3a3a3a", fg: "#f8f6f2", dim: "#a8a29a",
		red: "#ff77aa", yellow: "#e8c15a", green: "#9bd16a", blue: "#44bfbf", purple: "#d59be8",
		on:    "#1c1c1c",
		pillR: "#2a1620", pillY: "#33290f", pillG: "#1f2a14", pillB: "#132a2a", pillM: "#2a1a2e",
		strong: "#cfc9bf",
	},
}

// darkStrong is today's theme's grey for large text.
const darkStrong = "#bdae93"

// phoneLook is the classes for the page, the rules to add to its style,
// and the colour of the browser's own bar, for a configuration. With no
// key set: no class, no rule, and today's colour.
func phoneLook(c phoneConfig) (class, css, bar string) {
	var classes []string
	var b strings.Builder
	bar = "#282828"
	theme := c.Theme
	if p, ok := phonePalettes[theme]; ok {
		classes = append(classes, "t-"+theme)
		bar = p.bg
		t := "html.t-" + theme
		fmt.Fprintf(&b, "%s{--bg:%s;--card:%s;--line:%s;--fg:%s;--dim:%s;--red:%s;--yellow:%s;--green:%s;--blue:%s;--purple:%s}\n",
			t, p.bg, p.card, p.line, p.fg, p.dim, p.red, p.yellow, p.green, p.blue, p.purple)
		fmt.Fprintf(&b, "%s .note,%s button.go{color:%s}\n%s button.go{background:var(--blue)}\n%s .why{color:var(--dim)}\n", t, t, p.on, t, t)
		fmt.Fprintf(&b, "%s .pill.r{background:%s}%s .pill.y{background:%s}%s .pill.g{background:%s}%s .pill.b{background:%s}%s .pill.m{background:%s}\n",
			t, p.pillR, t, p.pillY, t, p.pillG, t, p.pillB, t, p.pillM)
		fmt.Fprintf(&b, "%s .card{border-top:1px solid var(--line);border-right:1px solid var(--line);border-bottom:1px solid var(--line)}\n%s button{border:1px solid var(--line)}\n", t, t)
	} else {
		theme = ""
	}
	if c.TextSize == "large" {
		classes = append(classes, "s-large")
		strong := darkStrong
		if p, ok := phonePalettes[theme]; ok {
			strong = p.strong
		}
		// About 15% larger, and its grey text with more contrast.
		fmt.Fprintf(&b, "html.s-large body{font-size:18.5px}\nhtml.s-large{--dim:%s}\nhtml.s-large .why{color:var(--dim)}\n", strong)
		b.WriteString("html.s-large .mono{font-size:14px}html.s-large .said{font-size:12.5px}html.s-large .term{font-size:var(--fit,11.5px)}\n")
	}
	if c.BottomBar {
		classes = append(classes, "bb")
		b.WriteString(`html.bb nav{position:fixed;top:auto;bottom:0;left:0;right:0;border-bottom:0;border-top:1px solid var(--line);padding:.2em .3em calc(.2em + env(safe-area-inset-bottom));overflow:visible}
html.bb nav a{flex:1;text-align:center;padding:.8em .1em;font-size:.9em;border-radius:12px}
html.bb nav a.on{box-shadow:none;background:var(--line)}
html.bb body{padding-top:env(safe-area-inset-top);padding-bottom:calc(4.4em + env(safe-area-inset-bottom))}
html.bb .bar{bottom:calc(3.6em + env(safe-area-inset-bottom));padding-bottom:.6em}
html.bb main{padding-bottom:13em}
html.bb .note{top:0}
`)
	}
	return strings.Join(classes, " "), b.String(), bar
}

// bottomTabs is the bar at the foot of the page: where the work is, the
// control session, and More for every other page. more is those pages.
func bottomTabs(tabs []phoneTab, moreOn bool) (bar, more []phoneTab) {
	take := func(id, name, as string) {
		for _, t := range tabs {
			if (id != "" && t.ID == id) || (id == "" && t.Name == name) {
				if as != "" {
					t.Name = as
				}
				bar = append(bar, t)
			}
		}
	}
	take("inbox", "", "")
	take("projects", "", "")
	take("tree", "", "Sessions")
	take("", "Control", "")
	for _, t := range tabs {
		if t.ID != "inbox" && t.ID != "projects" && t.ID != "tree" && t.Name != "Control" {
			moreOn = moreOn || t.On
			more = append(more, t)
		}
	}
	bar = append(bar, phoneTab{ID: "more", Name: "More", Href: "/?v=more", On: moreOn})
	return bar, more
}

// zooFrames is the animals crossing the phone's empty Inbox, as the
// terminal draws them (animals.go): a few crossings, one frame a step,
// for the page to show in turn. still is a frame with an animal in view,
// for a reader who asked for no motion.
func zooFrames(width int, seed uint64) (frames []string, still string) {
	if width < 20 {
		return nil, ""
	}
	wide := animalStart - 2
	steps := 4 * (width + wide)
	for i := 0; i < steps; i++ {
		frames = append(frames, strings.Join(animalLines(i, width, seed), "\n"))
	}
	return frames, frames[wide+width/2]
}

func zooJS(frames []string) template.JS {
	b, err := json.Marshal(frames)
	if err != nil {
		return template.JS("[]")
	}
	return template.JS(b)
}

// contrast is the contrast ratio of two colours written as #rrggbb, as
// the accessibility guidelines define it: 1 for none, 21 for black on
// white. Text needs 4.5.
func contrast(a, b string) float64 {
	la, lb := luminance(a), luminance(b)
	if la < lb {
		la, lb = lb, la
	}
	return (la + 0.05) / (lb + 0.05)
}

func luminance(hex string) float64 {
	hex = strings.TrimPrefix(hex, "#")
	if len(hex) != 6 {
		return 0
	}
	var l float64
	for i, w := range []float64{0.2126, 0.7152, 0.0722} {
		v, _ := strconv.ParseUint(hex[2*i:2*i+2], 16, 8)
		c := float64(v) / 255
		if c <= 0.03928 {
			c /= 12.92
		} else {
			c = math.Pow((c+0.055)/1.055, 2.4)
		}
		l += w * c
	}
	return l
}

// manifestColour is the colour the home screen app opens in: the theme's
// background, or today's.
func manifestColour() string {
	if p, ok := phonePalettes[loadConfig().Phone.Theme]; ok {
		return p.bg
	}
	return "#1d2021"
}

// zooSeed picks which animals come, anew for each page.
func zooSeed() uint64 { return rand.Uint64() | 1 }
