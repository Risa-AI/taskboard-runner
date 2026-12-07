package uispec

import (
	"fmt"
	"strings"
	"testing"

	"github.com/Risa-AI/taskboard-runner/pkg/protocol"
)

func f(name, content string) protocol.File { return protocol.File{Name: name, Content: content} }

// A suite written the way the design asks -- a setup file, specs, a helper,
// imports spread over lines -- must pass untouched: a false refusal stops a
// team saving a suite that would have run.
func TestCheck_AWellFormedSuiteHasNoProblem(t *testing.T) {
	files := []protocol.File{
		f("01-login.setup.ts", "import { test as setup, expect } from '@playwright/test';\nsetup('sign in', async ({ page }) => {});\n"),
		f("02-orders.spec.ts", "import {\n  test,\n  expect,\n} from \"@playwright/test\";\nimport { suffix } from './09-data';\nimport type { Page } from '@playwright/test';\nconst names = Array.from('abc');\ntest('lists', async ({ page }) => { await page.getByText('from \"elsewhere\"').click(); });\n"),
		f("09-data.ts", "export const suffix = () => Math.random().toString(36).slice(2);\n"),
		f("10-more.spec.ts", "import { test } from '@playwright/test';\nimport { suffix } from './09-data.ts';\ntest.describe('x', () => { test('y', async () => {}); });\n"),
	}
	if got := Check(files); len(got) != 0 {
		t.Fatalf("problems: %v", got)
	}
}

func TestCheck_EachRuleIsRefusedNamingTheFile(t *testing.T) {
	spec := "import { test } from '@playwright/test';\n"
	for _, tc := range []struct {
		name  string
		files []protocol.File
		want  string
	}{
		{"no NN", []protocol.File{f("orders.spec.ts", spec)}, "orders.spec.ts: name it NN-name.spec.ts"},
		{"one digit", []protocol.File{f("1-orders.spec.ts", spec)}, "1-orders.spec.ts: name it"},
		{"javascript", []protocol.File{f("01-orders.spec.js", spec)}, "01-orders.spec.js: name it"},
		{"a folder", []protocol.File{f("e2e/01-orders.spec.ts", spec)}, "e2e/01-orders.spec.ts: a file name is a name only"},
		{"a way out", []protocol.File{f("../01-orders.spec.ts", spec)}, "../01-orders.spec.ts: a file name is a name only"},
		{"a backslash", []protocol.File{f(`a\01-orders.spec.ts`, spec)}, `a\01-orders.spec.ts: a file name is a name only`},
		{"twice", []protocol.File{f("01-a.spec.ts", spec), f("01-a.spec.ts", spec)}, "01-a.spec.ts: two files have this name"},
		{"too large", []protocol.File{f("01-a.spec.ts", spec+strings.Repeat("x", MaxFileBytes))}, "01-a.spec.ts: is 257 KB; a file is at most 256 KB"},
		{"a package", []protocol.File{f("01-a.spec.ts", spec+"import _ from 'lodash';\n")}, `01-a.spec.ts: imports "lodash"`},
		{"a bare import", []protocol.File{f("01-a.spec.ts", spec+"import 'dotenv/config';\n")}, `01-a.spec.ts: imports "dotenv/config"`},
		{"require", []protocol.File{f("01-a.spec.ts", spec+"const fs = require('fs');\n")}, `01-a.spec.ts: imports "fs"`},
		{"dynamic import", []protocol.File{f("01-a.spec.ts", spec+"const m = await import('node:fs');\n")}, `01-a.spec.ts: imports "node:fs"`},
		{"export from", []protocol.File{f("01-a.ts", "export * from 'zod';\n")}, `01-a.ts: imports "zod"`},
		{"a helper not in the suite", []protocol.File{f("01-a.spec.ts", spec+"import { x } from './02-gone';\n")}, `01-a.spec.ts: imports "./02-gone"`},
		{"a spec as a helper", []protocol.File{f("01-a.setup.ts", spec), f("02-b.spec.ts", spec+"import { x } from './01-a.setup';\n")}, `02-b.spec.ts: imports "./01-a.setup"`},
		{"test.only", []protocol.File{f("01-a.spec.ts", spec+"test.only('x', async () => {});\n")}, "01-a.spec.ts: has .only"},
		{"describe.only", []protocol.File{f("01-a.spec.ts", spec+"test.describe.only('x', () => {});\n")}, "01-a.spec.ts: has .only"},
		{"serial.only", []protocol.File{f("01-a.spec.ts", spec+"test.describe.serial.only ('x', () => {});\n")}, "01-a.spec.ts: has .only"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := Check(tc.files)
			if len(got) != 1 || !strings.HasPrefix(got[0].String(), tc.want) {
				t.Fatalf("Check = %v, want one problem starting %q", got, tc.want)
			}
		})
	}
}

func TestCheck_AtMost50Files(t *testing.T) {
	var files []protocol.File
	for i := 0; i < MaxFiles; i++ {
		files = append(files, f(fmt.Sprintf("%02d-a.spec.ts", i), ""))
	}
	if got := Check(files); len(got) != 0 {
		t.Fatalf("50 files: %v", got)
	}
	files = append(files, f("99-b.spec.ts", ""))
	got := Check(files)
	if len(got) != 1 || got[0].String() != "a UI suite has at most 50 files, this one has 51" {
		t.Fatalf("51 files: %v", got)
	}
}

func TestIsSpecAndIsSetup(t *testing.T) {
	if !IsSpec("01-a.spec.ts") || IsSpec("01-a.setup.ts") || IsSpec("01-a.ts") {
		t.Error("IsSpec")
	}
	if !IsSetup("01-a.setup.ts") || IsSetup("01-a.spec.ts") || IsSetup("01-a.ts") {
		t.Error("IsSetup")
	}
}
