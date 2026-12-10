package verify

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// WriteSampleSourceRepo writes a deterministic, self-contained Go module that
// mirrors the scale verification shape at the SOURCE level: 40 packages with
// 50 worker functions each (2000 symbols), a core package defining
// TargetFunc with many resolved callers, and dynamic/unknown-receiver call
// sites whose leaf name is TargetFunc (recorded as unresolved hints by the
// indexing pipeline). The exact 2000/8000/500 graph contract is reproduced
// deterministically by BuildScaleGraph; this source tree lets the real
// gographctx CLI/MCP binary be exercised end-to-end against a generated repo.
func WriteSampleSourceRepo(root string) error {
	if err := os.MkdirAll(filepath.Join(root, "core"), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/ggctask\n\ngo 1.22\n"), 0o644); err != nil {
		return err
	}

	// core/target.go: the queried symbol plus a handful of internal callers.
	var core strings.Builder
	core.WriteString("package core\n\n")
	core.WriteString("// TargetFunc is the hot target symbol used by the acceptance checks.\n")
	core.WriteString("func TargetFunc(id int) int { return id + 1 }\n\n")
	core.WriteString("func coreCallerA() int { return TargetFunc(1) }\n")
	core.WriteString("func coreCallerB() int { return TargetFunc(2) }\n\n")
	core.WriteString("type dynamicHolder struct{}\n\n")
	core.WriteString("func (h dynamicHolder) invoke(v any) int {\n")
	core.WriteString("\t_ = v\n")
	core.WriteString("\treturn 0\n")
	core.WriteString("}\n\n")
	// Dynamic/unknown-receiver calls with leaf TargetFunc become unresolved
	// call sites that may plausibly target core.TargetFunc.
	core.WriteString("func dynamicHints(x any) int {\n")
	for i := 0; i < 12; i++ {
		fmt.Fprintf(&core, "\tv%d := x.(interface{ TargetFunc(int) int })\n\t_ = v%d.TargetFunc(%d)\n", i, i, i)
	}
	core.WriteString("\treturn coreCallerA() + coreCallerB()\n}\n")
	if err := os.WriteFile(filepath.Join(root, "core", "target.go"), []byte(core.String()), 0o644); err != nil {
		return err
	}

	// 40 packages x 50 worker functions = 2000 worker symbols. Each file also
	// emits a few intra-package calls and one cross-package call to
	// core.TargetFunc, producing thousands of call edges.
	for p := 0; p < 40; p++ {
		pkgDir := filepath.Join(root, fmt.Sprintf("pkg%02d", p))
		if err := os.MkdirAll(pkgDir, 0o755); err != nil {
			return err
		}
		var sb strings.Builder
		fmt.Fprintf(&sb, "package pkg%02d\n\n", p)
		sb.WriteString("import \"example.com/ggctask/core\"\n\n")
		for w := 0; w < 50; w++ {
			idx := p*50 + w
			fmt.Fprintf(&sb, "// Worker_%06d is deterministic sample symbol %d.\n", idx, idx)
			fmt.Fprintf(&sb, "func Worker_%06d(raw string) string {\n", idx)
			fmt.Fprintf(&sb, "\tnorm := clean_%02d(raw)\n", p)
			if w%3 == 0 {
				fmt.Fprintf(&sb, "\t_ = core.TargetFunc(%d)\n", idx%1000)
			}
			if w > 0 {
				fmt.Fprintf(&sb, "\t_ = Worker_%06d(norm)\n", idx-1)
			}
			sb.WriteString("\treturn norm\n}\n\n")
		}
		fmt.Fprintf(&sb, "func clean_%02d(v string) string { return v }\n", p)
		if err := os.WriteFile(filepath.Join(pkgDir, fmt.Sprintf("workers_%02d.go", p)), []byte(sb.String()), 0o644); err != nil {
			return err
		}
	}

	// A top-level app package with the 500 unresolved-style dynamic call
	// sites referencing the TargetFunc leaf name across 25 files.
	appDir := filepath.Join(root, "app")
	if err := os.MkdirAll(appDir, 0o755); err != nil {
		return err
	}
	for f := 0; f < 25; f++ {
		var sb strings.Builder
		sb.WriteString("package app\n\n")
		sb.WriteString("import \"example.com/ggctask/core\"\n\n")
		for i := 0; i < 20; i++ {
			idx := f*20 + i
			fmt.Fprintf(&sb, "func unresolvedCall_%04d(rcv any) {\n", idx)
			fmt.Fprintf(&sb, "\t// Dynamic receiver: resolver records an unresolved site with leaf TargetFunc.\n")
			fmt.Fprintf(&sb, "\tif c, ok := rcv.(interface{ TargetFunc(int) int }); ok {\n")
			fmt.Fprintf(&sb, "\t\t_ = c.TargetFunc(%d)\n", idx)
			sb.WriteString("\t}\n")
			if i%5 == 0 {
				sb.WriteString("\t_ = core.TargetFunc(0)\n")
			}
			sb.WriteString("}\n\n")
		}
		if err := os.WriteFile(filepath.Join(appDir, fmt.Sprintf("calls_%02d.go", f)), []byte(sb.String()), 0o644); err != nil {
			return err
		}
	}
	return nil
}
