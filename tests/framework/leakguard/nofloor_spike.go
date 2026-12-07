/*
Copyright 2026 The Rook Authors. All rights reserved.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package leakguard

// A research spike, not for merging: with every length floor removed, it
// records which encoded form of which secret each exact-match finding is,
// with a few masked excerpts, so that what the floors kept out can be
// classified without a value leaving the run. In an excerpt the matched form
// reads «M» and any form of a secret of at least spikeMaskMin bytes reads «S».

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode"
)

const (
	spikeFile     = "nofloor-spike.jsonl"
	spikeMaskMin  = 4
	spikeContext  = 100
	spikeSamples  = 3
	spikeMatchTag = "\x00M\x00"
	spikeMaskTag  = "\x00S\x00"
)

var spikeEncodings = []string{"raw", "base64", "decimal", "gosyntax", "hex", "queryescape", "quoted", "json-html", "json"}

type spikeKey struct{ what, kind string }

type spikeAgg struct {
	What     string         `json:"what"`
	Kind     string         `json:"kind"`
	ValueLen int            `json:"valueLen"`
	Class    string         `json:"class"`
	Lines    int            `json:"lines"`
	Files    map[string]int `json:"files"`
	Samples  []string       `json:"samples"`
	sampled  map[string]bool
}

type spikeCollector struct {
	mu    sync.Mutex
	kinds map[string]map[string]string
	masks [][]byte
	aggs  map[spikeKey]*spikeAgg
}

func newSpikeCollector(secrets []exactSecret) *spikeCollector {
	c := &spikeCollector{kinds: map[string]map[string]string{}, aggs: map[spikeKey]*spikeAgg{}}
	for _, s := range secrets {
		c.kinds[s.what] = spikeFormKinds(s.value)
		if len(s.value) < spikeMaskMin {
			continue
		}
		for _, f := range s.forms {
			if len(f) >= spikeMaskMin {
				c.masks = append(c.masks, f)
			}
		}
	}
	slices.SortFunc(c.masks, func(a, b []byte) int { return len(b) - len(a) })
	return c
}

func spikeFormKinds(value string) map[string]string {
	kinds := map[string]string{}
	add := func(prefix string, forms []string) {
		for i, f := range forms {
			if _, ok := kinds[f]; !ok {
				kinds[f] = prefix + spikeEncodings[i]
			}
		}
	}
	add("", encodedForms(value))
	if strings.Contains(value, "\n") {
		add("trimmed-", encodedForms(strings.TrimRight(value, "\r\n")))
		for line := range strings.Lines(value) {
			if line = strings.TrimSpace(line); line != "" {
				if _, ok := kinds[line]; !ok {
					kinds[line] = "line"
				}
			}
		}
	}
	return kinds
}

func spikeClass(value string) string {
	var classes []string
	has := func(name string, f func(rune) bool) {
		if strings.ContainsFunc(value, f) {
			classes = append(classes, name)
		}
	}
	has("digit", unicode.IsDigit)
	has("lower", unicode.IsLower)
	has("upper", unicode.IsUpper)
	has("space", unicode.IsSpace)
	has("other", func(r rune) bool {
		return !unicode.IsDigit(r) && !unicode.IsLetter(r) && !unicode.IsSpace(r)
	})
	return strings.Join(classes, "+")
}

func (c *spikeCollector) record(s exactSecret, form, line []byte, loc Location) {
	c.mu.Lock()
	defer c.mu.Unlock()
	kind := c.kinds[s.what][string(form)]
	if kind == "" {
		kind = "unknown"
	}
	k := spikeKey{what: s.what, kind: kind}
	a := c.aggs[k]
	if a == nil {
		a = &spikeAgg{
			What: s.what, Kind: kind, ValueLen: len(s.value), Class: spikeClass(s.value),
			Files: map[string]int{}, sampled: map[string]bool{},
		}
		c.aggs[k] = a
	}
	a.Lines++
	a.Files[loc.File]++
	if len(a.Samples) < spikeSamples && !a.sampled[loc.File] {
		a.sampled[loc.File] = true
		a.Samples = append(a.Samples, loc.File+":"+strconv.Itoa(loc.Line)+": "+c.excerpt(form, line))
	}
}

func (c *spikeCollector) excerpt(form, line []byte) string {
	// Longest first, so that a short match inside a longer secret never
	// breaks that secret's mask.
	text := bytes.TrimRight(line, "\r\n")
	matched := false
	for _, m := range c.masks {
		if !matched && len(m) <= len(form) {
			text = bytes.ReplaceAll(text, form, []byte(spikeMatchTag))
			matched = true
		}
		if !bytes.Equal(m, form) {
			text = bytes.ReplaceAll(text, m, []byte(spikeMaskTag))
		}
	}
	if !matched {
		text = bytes.ReplaceAll(text, form, []byte(spikeMatchTag))
	}
	i := bytes.Index(text, []byte(spikeMatchTag))
	prefix := ""
	if i < 0 {
		prefix, i = "[match only inside a masked secret] ", 0
	}
	start, end := max(0, i-spikeContext), min(len(text), i+len(spikeMatchTag)+spikeContext)
	out := string(text[start:end])
	out = strings.ReplaceAll(out, spikeMatchTag, "«M»")
	out = strings.ReplaceAll(out, spikeMaskTag, "«S»")
	out = strings.ToValidUTF8(out, "?")
	out = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, out)
	if start > 0 {
		out = "…" + out
	}
	out = prefix + out
	if end < len(text) {
		out += "…"
	}
	return out
}

func (c *spikeCollector) write(dir string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	aggs := make([]*spikeAgg, 0, len(c.aggs))
	for _, a := range c.aggs {
		aggs = append(aggs, a)
	}
	slices.SortFunc(aggs, func(a, b *spikeAgg) int {
		if a.Lines != b.Lines {
			return b.Lines - a.Lines
		}
		return strings.Compare(a.What+a.Kind, b.What+b.Kind)
	})
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	for _, a := range aggs {
		if err := enc.Encode(a); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, spikeFile), buf.Bytes(), 0o600)
}
