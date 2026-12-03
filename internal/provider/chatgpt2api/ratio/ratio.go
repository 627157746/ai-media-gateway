// Package ratio shares chatgpt2api's aspect ratio options between capability
// discovery and request encoding.
package ratio

// These Demo sizes map to the exact Web aspect ratios. The Demo's 2:3 and
// 3:2 are omitted because the Web backend rounds those to 3:4 and 4:3.
var presets = [...]struct{ name, size string }{
	{"auto", "auto"},
	{"1:1", "1024x1024"},
	{"3:4", "1024x1365"},
	{"4:3", "1365x1024"},
	{"9:16", "1088x1920"},
	{"16:9", "1920x1088"},
}

// Options returns the advertised aspect ratios in display order.
func Options() []string {
	out := make([]string, 0, len(presets))
	for _, p := range presets {
		out = append(out, p.name)
	}
	return out
}

// Size converts an aspect ratio to the value accepted by the upstream API.
func Size(name string) (string, bool) {
	for _, p := range presets {
		if name == p.name {
			return p.size, true
		}
	}
	return "", false
}
