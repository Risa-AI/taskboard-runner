// Package uispec holds the rules a UI suite's files must keep: what each may
// be named, how large it may be and what it may import. taskboard checks a
// version against them when it is saved, and the runner again before it runs
// one, from this one definition, so the two cannot disagree.
package uispec

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/Risa-AI/taskboard-runner/pkg/protocol"
)

const (
	// MaxFiles is the most files a UI suite may have.
	MaxFiles = 50
	// MaxFileBytes is the largest one file may be.
	MaxFileBytes = 256 << 10
	// Playwright is the one package a file may import: the image installs
	// nothing else.
	Playwright = "@playwright/test"
)

// A file is NN-name.spec.ts (tests), NN-name.setup.ts (runs first, signs
// in) or NN-name.ts (a helper the others import). NN orders them.
var name = regexp.MustCompile(`^[0-9]{2}-[A-Za-z0-9][A-Za-z0-9_-]*(\.spec|\.setup)?\.ts$`)

// What a file imports: an import or export statement's from '…' (over
// several lines too), a bare import '…', import('…') and require('…'). A
// "from" anywhere else, such as Array.from('…'), is not an import.
var imports = []*regexp.Regexp{
	regexp.MustCompile(`(?m)^\s*(?:import|export)\s[^;'"]*?\bfrom\s*['"]([^'"\n]+)['"]`),
	regexp.MustCompile(`(?m)^\s*import\s*['"]([^'"\n]+)['"]`),
	regexp.MustCompile(`\bimport\s*\(\s*['"]([^'"\n]+)['"]`),
	regexp.MustCompile(`\brequire\s*\(\s*['"]([^'"\n]+)['"]`),
}

// test.only, test.describe.only, describe.only and the like: Playwright runs
// only those and skips the rest of the suite, without failing.
var only = regexp.MustCompile(`\b(?:test|it|describe)(?:\.(?:describe|serial|parallel))*\.only\s*\(`)

// Problem is one rule a file breaks.
type Problem struct {
	File string
	Rule string
}

func (p Problem) String() string {
	if p.File == "" {
		return p.Rule
	}
	return p.File + ": " + p.Rule
}

// IsSpec reports whether a file name is a test file.
func IsSpec(file string) bool { return strings.HasSuffix(file, ".spec.ts") }

// IsSetup reports whether a file name is a setup file.
func IsSetup(file string) bool { return strings.HasSuffix(file, ".setup.ts") }

// Check lists every rule the files break, in file order; none means the
// suite may be saved and run.
func Check(files []protocol.File) []Problem {
	var out []Problem
	if len(files) > MaxFiles {
		out = append(out, Problem{Rule: fmt.Sprintf("a UI suite has at most %d files, this one has %d", MaxFiles, len(files))})
	}
	helpers := map[string]bool{}
	seen := map[string]bool{}
	for _, f := range files {
		if name.MatchString(f.Name) && !IsSpec(f.Name) && !IsSetup(f.Name) {
			helpers[strings.TrimSuffix(f.Name, ".ts")] = true
		}
	}
	for _, f := range files {
		switch {
		case strings.ContainsAny(f.Name, `/\`) || strings.Contains(f.Name, ".."):
			out = append(out, Problem{f.Name, "a file name is a name only, with no folder in it"})
			continue
		case !name.MatchString(f.Name):
			out = append(out, Problem{f.Name, "name it NN-name.spec.ts (tests), NN-name.setup.ts (sign-in) or NN-name.ts (a helper), NN being two digits"})
			continue
		case seen[f.Name]:
			out = append(out, Problem{f.Name, "two files have this name"})
			continue
		}
		seen[f.Name] = true
		if len(f.Content) > MaxFileBytes {
			out = append(out, Problem{f.Name, fmt.Sprintf("is %d KB; a file is at most %d KB", (len(f.Content)+1023)>>10, MaxFileBytes>>10)})
		}
		for _, re := range imports {
			for _, m := range re.FindAllStringSubmatch(f.Content, -1) {
				if spec := m[1]; !allowed(spec, helpers) {
					out = append(out, Problem{f.Name, fmt.Sprintf("imports %q; a file may import only %s and the suite's own helpers (./NN-name)", spec, Playwright)})
				}
			}
		}
		if only.MatchString(f.Content) {
			out = append(out, Problem{f.Name, "has .only, which would skip every other test; remove it"})
		}
	}
	return out
}

// allowed reports whether a file may import spec: Playwright, or one of the
// suite's helpers by its name, with or without .ts.
func allowed(spec string, helpers map[string]bool) bool {
	if spec == Playwright {
		return true
	}
	local, ok := strings.CutPrefix(spec, "./")
	if !ok {
		return false
	}
	return helpers[strings.TrimSuffix(local, ".ts")]
}
