package lang_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/roshankumar0036singh/gographctx/internal/graph"
	"github.com/roshankumar0036singh/gographctx/internal/parser"
	parserlang "github.com/roshankumar0036singh/gographctx/internal/parser/lang"
	"github.com/roshankumar0036singh/gographctx/internal/parser/treesitter"
	"github.com/roshankumar0036singh/gographctx/internal/resolver"
	resolverlang "github.com/roshankumar0036singh/gographctx/internal/resolver/lang"
)

func TestParseTSConfigAndPackageJSON(t *testing.T) {
	dir := t.TempDir()
	tsconfig := `{
  // Base TypeScript config with trailing commas
  "compilerOptions": {
    "baseUrl": "./src",
    "paths": {
      "@core/*": ["core/*"],
      "@ui": ["components/index.ts"],
    },
  },
}`
	if err := os.WriteFile(filepath.Join(dir, "tsconfig.json"), []byte(tsconfig), 0o600); err != nil {
		t.Fatalf("WriteFile tsconfig.json failed: %v", err)
	}
	cfg, err := resolverlang.ParseTSConfig(dir)
	if err != nil {
		t.Fatalf("ParseTSConfig failed: %v", err)
	}
	if cfg.BaseURL != "src" {
		t.Fatalf("expected BaseURL=src, got %q", cfg.BaseURL)
	}
	if len(cfg.Paths["@core/*"]) != 1 || cfg.Paths["@core/*"][0] != "core/*" {
		t.Fatalf("unexpected paths: %+v", cfg.Paths)
	}

	pkgJSON := `{
  "name": "acme-kit",
  "main": "./dist/index.cjs",
  "exports": {
    ".": {
      "import": "./dist/index.mjs",
      "default": "./dist/index.cjs"
    },
    "./format": "./dist/format.js"
  }
}`
	pkgPath := filepath.Join(dir, "package.json")
	if err := os.WriteFile(pkgPath, []byte(pkgJSON), 0o600); err != nil {
		t.Fatalf("WriteFile package.json failed: %v", err)
	}
	pkg, err := resolverlang.ParsePackageJSON(pkgPath)
	if err != nil {
		t.Fatalf("ParsePackageJSON failed: %v", err)
	}
	if pkg.Exports["."] != "./dist/index.mjs" || pkg.Exports["./format"] != "./dist/format.js" {
		t.Fatalf("unexpected package exports: %+v", pkg.Exports)
	}

	// Ensure unclosed /* comment at EOF does not fail or panic.
	unclosedDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(unclosedDir, "tsconfig.json"), []byte(`{"compilerOptions":{"baseUrl":"src"}} /* unclosed`), 0o600); err != nil {
		t.Fatalf("WriteFile unclosed tsconfig failed: %v", err)
	}
	uCfg, err := resolverlang.ParseTSConfig(unclosedDir)
	if err != nil || uCfg.BaseURL != "src" {
		t.Fatalf("ParseTSConfig unclosed comment = %+v, err=%v", uCfg, err)
	}
}

func TestTypeScriptAndJSXResolverEndToEnd(t *testing.T) {
	repoDir := t.TempDir()
	tsconfig := `{
  "compilerOptions": {
    "baseUrl": ".",
    "paths": {
      "@core/*": ["src/core/*"],
      "@components": ["src/components/index.ts"]
    }
  }
}`
	if err := os.WriteFile(filepath.Join(repoDir, "tsconfig.json"), []byte(tsconfig), 0o600); err != nil {
		t.Fatalf("WriteFile tsconfig.json failed: %v", err)
	}
	nmDir := filepath.Join(repoDir, "node_modules", "acme-logger")
	if err := os.MkdirAll(nmDir, 0o755); err != nil {
		t.Fatalf("MkdirAll node_modules failed: %v", err)
	}
	if err := os.WriteFile(filepath.Join(nmDir, "package.json"), []byte(`{"name":"acme-logger","main":"./index.js"}`), 0o600); err != nil {
		t.Fatalf("WriteFile node_modules package.json failed: %v", err)
	}
	if err := os.WriteFile(filepath.Join(nmDir, "index.js"), []byte(`export function info(msg) { return msg; }`), 0o600); err != nil {
		t.Fatalf("WriteFile node_modules index.js failed: %v", err)
	}

	mgr, err := treesitter.NewManager()
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer mgr.Close()

	reg := parser.NewRegistry()
	if _, err := parserlang.RegisterTypeScript(reg, mgr); err != nil {
		t.Fatalf("RegisterTypeScript failed: %v", err)
	}
	if _, err := parserlang.RegisterTSX(reg, mgr); err != nil {
		t.Fatalf("RegisterTSX failed: %v", err)
	}
	if _, err := parserlang.RegisterJavaScript(reg, mgr); err != nil {
		t.Fatalf("RegisterJavaScript failed: %v", err)
	}
	coord, err := parser.NewCoordinator(reg, parser.CoordinatorConfig{DeterministicSort: true})
	if err != nil {
		t.Fatalf("NewCoordinator failed: %v", err)
	}

	batch, err := coord.ParseFiles(context.Background(), []parser.FileInput{
		{
			Path: "src/core/base.ts",
			Source: []byte(`export class BaseRepo {
  connect(): string {
    return "connected";
  }
}
`),
		},
		{
			Path: "src/core/store.ts",
			Source: []byte(`import { BaseRepo } from "./base";

export class OrderStore extends BaseRepo {
  save(id: string): string {
    return this.connect();
  }
}
`),
		},
		{
			Path: "src/core/index.ts",
			Source: []byte(`export { OrderStore as RepoStore } from "./store";
`),
		},
		{
			Path: "src/utils/format.js",
			Source: []byte(`function cleanId(raw) {
  return raw.trim();
}
module.exports = { cleanId };
`),
		},
		{
			Path: "src/components/Banner.tsx",
			Source: []byte(`export function Banner() {
  return null;
}
`),
		},
		{
			Path: "src/components/index.ts",
			Source: []byte(`export * from "./Banner";
`),
		},
		{
			Path: "src/app.tsx",
			Source: []byte(`import { info } from "acme-logger";
import { RepoStore } from "@core/index";
import * as UI from "@components";
import { Banner } from "@components";
const fmt = require("./utils/format");

function localAudit(id: string): void {
  info(id);
}

export class OrderPage {
  private readonly store: RepoStore;

  constructor(store: RepoStore) {
    this.store = store;
  }

  renderOrder(id: string): string {
    const clean = fmt.cleanId(id);
    localAudit(clean);
    <Banner />;
    <UI.Banner />;
    const adHoc = new RepoStore();
    return adHoc.save(clean) + this.store.save(clean);
  }
}
`),
		},
	})
	if err != nil || len(batch.Errors) > 0 {
		t.Fatalf("ParseFiles failed: err=%v errs=%v", err, batch.Errors)
	}

	g := graph.New()
	for _, pf := range batch.Files {
		if err := resolverlang.AddParsedFileToGraph(g, pf); err != nil {
			t.Fatalf("AddParsedFileToGraph(%q) failed: %v", pf.Path, err)
		}
	}

	resReg := resolver.NewRegistry()
	resReg.MustRegister(resolverlang.NewTypeScriptResolver())
	resReg.MustRegister(resolverlang.NewTSXResolver())
	resReg.MustRegister(resolverlang.NewJavaScriptResolver())

	resByFile := make(map[string]*resolver.FileResolution, len(batch.Files))
	g.View(func(view *graph.ReadView) {
		rc := &resolver.ResolutionContext{
			View:      view,
			NameIndex: batch.NameIndex,
			RepoRoot:  repoDir,
		}
		rc.IndexFiles(batch.Files)

		for _, pf := range batch.Files {
			fr, err := resReg.ResolveFile(context.Background(), pf, rc)
			if err != nil {
				t.Fatalf("ResolveFile(%q) failed: %v", pf.Path, err)
			}
			for _, rcCall := range fr.Resolved {
				if err := rcCall.Validate(); err != nil {
					t.Errorf("invalid ResolvedCall in %s: %v", pf.Path, err)
				}
			}
			for _, ucCall := range fr.Unresolved {
				if err := ucCall.Validate(); err != nil {
					t.Errorf("invalid UnresolvedCall in %s: %v", pf.Path, err)
				}
			}
			resByFile[pf.Path] = fr
		}
	})

	appRes := resByFile["src/app.tsx"]
	if appRes == nil {
		t.Fatalf("missing resolution for src/app.tsx")
	}

	// Verify node_modules resolution in Imports (TargetFile set & IsExternal=true).
	var sawNodeMod bool
	for _, imp := range appRes.Imports {
		if imp.ImportPath == "acme-logger" {
			if !imp.IsExternal || imp.TargetFile != "node_modules/acme-logger/index.js" {
				t.Fatalf("expected node_modules/acme-logger/index.js external import, got %+v", imp)
			}
			sawNodeMod = true
		}
	}
	if !sawNodeMod {
		t.Fatalf("missing acme-logger import in app.tsx: %+v", appRes.Imports)
	}

	hasResolved := func(fr *resolver.FileResolution, targetQName string, tier graph.ResolutionTier) bool {
		for _, rcCall := range fr.Resolved {
			if rcCall.TargetQName == targetQName && rcCall.Tier == tier {
				return true
			}
		}
		return false
	}

	checks := []struct {
		target string
		tier   graph.ResolutionTier
		desc   string
	}{
		{"src/utils/format::cleanId", resolver.TierQualifiedImport, "CommonJS require fmt.cleanId()"},
		{"src/app::localAudit", resolver.TierLocal, "same-file localAudit()"},
		{"src/components/Banner::Banner", resolver.TierQualifiedImport, "JSX <Banner /> via barrel export *"},
		{"src/core/store::OrderStore", resolver.TierQualifiedImport, "new RepoStore() via @core/index barrel re-export"},
		{"src/core/store::OrderStore::save", resolver.TierReceiverType, "adHoc.save() / this.store.save()"},
	}
	for _, chk := range checks {
		if !hasResolved(appRes, chk.target, chk.tier) {
			t.Errorf("app.tsx missing %s (%s @ tier %s); resolved=%+v unresolved=%+v",
				chk.desc, chk.target, chk.tier, appRes.Resolved, appRes.Unresolved)
		}
	}

	// Verify inherited `this.connect()` in src/core/store.ts -> BaseRepo::connect.
	storeRes := resByFile["src/core/store.ts"]
	if !hasResolved(storeRes, "src/core/base::BaseRepo::connect", resolver.TierSelf) {
		t.Fatalf("store.ts expected TierSelf inherited BaseRepo::connect, got resolved=%+v", storeRes.Resolved)
	}

	// Verify node_modules `info(id)` classified as CallStatusExternal.
	var sawExtInfo bool
	for _, uc := range appRes.Unresolved {
		if uc.CalleeExpr == "info" && uc.Status == graph.CallStatusExternal {
			sawExtInfo = true
		}
	}
	if !sawExtInfo {
		t.Fatalf("expected external call classification for info(id); unresolved=%+v", appRes.Unresolved)
	}
}

func TestJSIdiomaticCommonJSResolutionAbove85(t *testing.T) {
	files := map[string]string{
		"index.js": `
module.exports = require('./lib/app');
`,
		"lib/app.js": `
const proto = require('./proto');
const mixin = require('merge-descriptors');

exports = module.exports = createApp;

function createApp() {
	const app = function() {};
	mixin(app, proto, false);
	app.init();
	return app;
}
`,
		"lib/proto.js": `
const path = require('node:path');
const join = path.join;
const res = exports = module.exports = {};

res.init = function init() {
	const self = this;
	self.configure('views');
	return join('a', 'b');
};

res.set = res.header = function header(k, v) {
	return k;
};

res.configure = function configure(key) {
	this.set(key, true);
};
`,
		"test/app.test.js": `
const express = require('..');
const assert = require('node:assert');

describe('app', function() {
	function helper() {
		const app = express();
		app.configure('env');
		app.set('x', 'y');
	}
	it('works', function() {
		helper();
		assert.ok(true);
	});
});
`,
	}

	mgr, err := treesitter.NewManager()
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer mgr.Close()

	reg := parser.NewRegistry()
	if _, err := parserlang.RegisterJavaScript(reg, mgr); err != nil {
		t.Fatalf("RegisterJavaScript failed: %v", err)
	}
	coord, err := parser.NewCoordinator(reg, parser.CoordinatorConfig{DeterministicSort: true})
	if err != nil {
		t.Fatalf("NewCoordinator failed: %v", err)
	}
	var inputs []parser.FileInput
	for p, src := range files {
		inputs = append(inputs, parser.FileInput{Path: p, Source: []byte(src)})
	}
	batch, err := coord.ParseFiles(context.Background(), inputs)
	if err != nil || len(batch.Errors) > 0 {
		t.Fatalf("ParseFiles failed: err=%v errs=%v", err, batch.Errors)
	}
	g := graph.New()
	for _, pf := range batch.Files {
		if err := resolverlang.AddParsedFileToGraph(g, pf); err != nil {
			t.Fatalf("AddParsedFileToGraph(%q) failed: %v", pf.Path, err)
		}
	}
	resReg := resolver.NewRegistry()
	resReg.MustRegister(resolverlang.NewJavaScriptResolver())

	var totalResolved, totalUnresolved int
	g.View(func(view *graph.ReadView) {
		rc := &resolver.ResolutionContext{
			View:      view,
			NameIndex: batch.NameIndex,
		}
		rc.IndexFiles(batch.Files)
		for _, pf := range batch.Files {
			fr, err := resReg.ResolveFile(context.Background(), pf, rc)
			if err != nil {
				t.Fatalf("ResolveFile(%q) failed: %v", pf.Path, err)
			}
			totalResolved += len(fr.Resolved)
			for _, u := range fr.Unresolved {
				if u.Status != graph.CallStatusExternal {
					totalUnresolved++
				}
			}
		}
	})
	cov := float64(totalResolved) / float64(totalResolved+totalUnresolved)
	if cov < 0.85 {
		t.Fatalf("expected JS resolution coverage >= 0.85, got %.4f (resolved=%d, unresolved=%d)", cov, totalResolved, totalUnresolved)
	}
}

func TestJSJSDocCrossFileResolution(t *testing.T) {
	files := map[string]string{
		"lib/store.js": `
export class OrderStore {
	save(id) {
		return id;
	}
}
`,
		"lib/handler.js": `
import { OrderStore } from './store.js';

/**
 * @param {OrderStore} store
 * @param {String} rawId
 */
export function handleOrder(store, rawId) {
	const trimmed = rawId.trim();
	/** @type {OrderStore} */
	const backup = getBackupStore();
	backup.save(trimmed);
	return store.save(trimmed);
}
`,
	}

	mgr, err := treesitter.NewManager()
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer mgr.Close()

	reg := parser.NewRegistry()
	if _, err := parserlang.RegisterJavaScript(reg, mgr); err != nil {
		t.Fatalf("RegisterJavaScript failed: %v", err)
	}
	coord, err := parser.NewCoordinator(reg, parser.CoordinatorConfig{DeterministicSort: true})
	if err != nil {
		t.Fatalf("NewCoordinator failed: %v", err)
	}
	var inputs []parser.FileInput
	for p, src := range files {
		inputs = append(inputs, parser.FileInput{Path: p, Source: []byte(src)})
	}
	batch, err := coord.ParseFiles(context.Background(), inputs)
	if err != nil || len(batch.Errors) > 0 {
		t.Fatalf("ParseFiles failed: err=%v errs=%v", err, batch.Errors)
	}
	g := graph.New()
	for _, pf := range batch.Files {
		if err := resolverlang.AddParsedFileToGraph(g, pf); err != nil {
			t.Fatalf("AddParsedFileToGraph(%q) failed: %v", pf.Path, err)
		}
	}
	resReg := resolver.NewRegistry()
	resReg.MustRegister(resolverlang.NewJavaScriptResolver())

	var saveCalls int
	var unresNonExt int
	g.View(func(view *graph.ReadView) {
		rc := &resolver.ResolutionContext{
			View:      view,
			NameIndex: batch.NameIndex,
		}
		rc.IndexFiles(batch.Files)
		for _, pf := range batch.Files {
			fr, err := resReg.ResolveFile(context.Background(), pf, rc)
			if err != nil {
				t.Fatalf("ResolveFile(%q) failed: %v", pf.Path, err)
			}
			for _, rcCall := range fr.Resolved {
				if rcCall.TargetQName == "lib/store::OrderStore::save" {
					saveCalls++
				}
			}
			for _, uc := range fr.Unresolved {
				if uc.Status != graph.CallStatusExternal {
					unresNonExt++
				}
			}
		}
	})
	if saveCalls != 2 {
		t.Fatalf("expected 2 resolved save() calls via JSDoc @param + @type, got %d", saveCalls)
	}
	// Only getBackupStore() is unresolved (external/unknown helper); rawId.trim() must be external.
	if unresNonExt != 1 {
		t.Fatalf("expected 1 non-external unresolved call (getBackupStore), got %d", unresNonExt)
	}
}

func runTSFilesTestHelper(t *testing.T, repoDir string, files map[string]string) (*graph.Graph, map[string]*resolver.FileResolution) {
	t.Helper()

	var inputs []parser.FileInput
	for rel, src := range files {
		full := filepath.Join(repoDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("MkdirAll(%q) failed: %v", rel, err)
		}
		if err := os.WriteFile(full, []byte(src), 0o600); err != nil {
			t.Fatalf("WriteFile(%q) failed: %v", rel, err)
		}
		inputs = append(inputs, parser.FileInput{
			Path:   rel,
			Source: []byte(src),
		})
	}

	mgr, err := treesitter.NewManager()
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer mgr.Close()

	reg := parser.NewRegistry()
	if _, err := parserlang.RegisterTypeScript(reg, mgr); err != nil {
		t.Fatalf("RegisterTypeScript failed: %v", err)
	}
	if _, err := parserlang.RegisterTSX(reg, mgr); err != nil {
		t.Fatalf("RegisterTSX failed: %v", err)
	}
	if _, err := parserlang.RegisterJavaScript(reg, mgr); err != nil {
		t.Fatalf("RegisterJavaScript failed: %v", err)
	}
	coord, err := parser.NewCoordinator(reg, parser.CoordinatorConfig{DeterministicSort: true})
	if err != nil {
		t.Fatalf("NewCoordinator failed: %v", err)
	}

	batch, err := coord.ParseFiles(context.Background(), inputs)
	if err != nil || len(batch.Errors) > 0 {
		t.Fatalf("ParseFiles failed: err=%v errs=%v", err, batch.Errors)
	}

	g := graph.New()
	for _, pf := range batch.Files {
		if err := resolverlang.AddParsedFileToGraph(g, pf); err != nil {
			t.Fatalf("AddParsedFileToGraph(%q) failed: %v", pf.Path, err)
		}
	}

	resReg := resolver.NewRegistry()
	resReg.MustRegister(resolverlang.NewTypeScriptResolver())
	resReg.MustRegister(resolverlang.NewTSXResolver())
	resReg.MustRegister(resolverlang.NewJavaScriptResolver())

	resByFile := make(map[string]*resolver.FileResolution, len(batch.Files))
	g.View(func(view *graph.ReadView) {
		rc := &resolver.ResolutionContext{
			View:      view,
			NameIndex: batch.NameIndex,
			RepoRoot:  repoDir,
		}
		rc.IndexFiles(batch.Files)

		for _, pf := range batch.Files {
			fr, err := resReg.ResolveFile(context.Background(), pf, rc)
			if err != nil {
				t.Fatalf("ResolveFile(%q) failed: %v", pf.Path, err)
			}
			for _, rcCall := range fr.Resolved {
				if err := rcCall.Validate(); err != nil {
					t.Errorf("invalid ResolvedCall in %s: %v", pf.Path, err)
				}
			}
			for _, ucCall := range fr.Unresolved {
				if err := ucCall.Validate(); err != nil {
					t.Errorf("invalid UnresolvedCall in %s: %v", pf.Path, err)
				}
			}
			resByFile[pf.Path] = fr
		}
	})

	return g, resByFile
}

func assertResolvedTarget(t *testing.T, fr *resolver.FileResolution, desc, targetQName string) {
	t.Helper()
	for _, rc := range fr.Resolved {
		if rc.TargetQName == targetQName {
			return
		}
	}
	t.Fatalf("missing resolved call %q -> %q in %s (resolved=%+v, unresolved=%+v)", desc, targetQName, fr.Path, fr.Resolved, fr.Unresolved)
}

func assertExternalCall(t *testing.T, fr *resolver.FileResolution, calleeExpr string) {
	t.Helper()
	for _, uc := range fr.Unresolved {
		if uc.CalleeExpr == calleeExpr {
			if uc.Status != graph.CallStatusExternal {
				t.Fatalf("expected call %q in %s to be external, got status=%s reason=%s", calleeExpr, fr.Path, uc.Status, uc.Reason)
			}
			return
		}
	}
	t.Fatalf("expected external unresolved call %q in %s, not found (unresolved=%+v, resolved=%+v)", calleeExpr, fr.Path, fr.Unresolved, fr.Resolved)
}

func TestTSMonorepoWorkspacesExportsAndCustomConditions(t *testing.T) {
	repoDir := t.TempDir()

	writeFile := func(rel, content string) {
		t.Helper()
		full := filepath.Join(repoDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("MkdirAll(%q) failed: %v", rel, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatalf("WriteFile(%q) failed: %v", rel, err)
		}
	}

	writeFile("package.json", `{
  "name": "monorepo",
  "workspaces": ["packages/*"]
}`)
	writeFile("tsconfig.json", `{
  "compilerOptions": {
    "customConditions": ["@acme/source"]
  }
}`)
	writeFile("packages/core/package.json", `{
  "name": "@acme/core",
  "exports": {
    ".": {
      "@acme/source": "./src/index.ts",
      "default": "./dist/index.js"
    },
    "./mini": {
      "@acme/source": "./src/mini/index.ts",
      "default": "./dist/mini/index.js"
    },
    "./locales/*": {
      "@acme/source": "./src/locales/*.ts",
      "default": "./dist/locales/*.js"
    }
  }
}`)

	_, resByFile := runTSFilesTestHelper(t, repoDir, map[string]string{
		"packages/core/src/util.ts": `export function assertEqual<A, B>(a: A, b: B): boolean {
  return a === (b as unknown as A);
}
`,
		"packages/core/src/schemas.ts": `export function createString(): string {
  return "s";
}
`,
		"packages/core/src/external.ts": `export * as util from "./util";
export { createString as string } from "./schemas";
`,
		"packages/core/src/index.ts": `import * as z from "./external";
export { z };
export default z;
`,
		"packages/core/src/mini/index.ts": `export function miniNumber(): number {
  return 42;
}
`,
		"packages/core/src/locales/en.ts": `export function getLocale(): string {
  return "en";
}
`,
		"packages/app/src/main.ts": `import zDefault, { z } from "@acme/core";
import * as mini from "@acme/core/mini";
import { getLocale } from "@acme/core/locales/en";

export function run(): void {
  z.string();
  zDefault.util.assertEqual(1, 1);
  mini.miniNumber();
  getLocale();
}
`,
	})

	mainRes := resByFile["packages/app/src/main.ts"]
	if mainRes == nil {
		t.Fatalf("missing resolution for packages/app/src/main.ts")
	}

	expectedTargets := map[string]string{
		"@acme/core":            "packages/core/src/index.ts",
		"@acme/core/mini":       "packages/core/src/mini/index.ts",
		"@acme/core/locales/en": "packages/core/src/locales/en.ts",
	}
	seen := map[string]bool{}
	for _, imp := range mainRes.Imports {
		want, ok := expectedTargets[imp.ImportPath]
		if !ok {
			continue
		}
		if imp.IsExternal {
			t.Fatalf("expected workspace import %q to be internal (IsExternal=false), got %+v", imp.ImportPath, imp)
		}
		if imp.TargetFile != want {
			t.Fatalf("expected import %q -> %q, got %q", imp.ImportPath, want, imp.TargetFile)
		}
		seen[imp.ImportPath] = true
	}
	if len(seen) != len(expectedTargets) {
		t.Fatalf("missing expected workspace imports: seen=%+v all=%+v", seen, mainRes.Imports)
	}

	assertResolvedTarget(t, mainRes, "z.string", "packages/core/src/schemas::createString")
	assertResolvedTarget(t, mainRes, "zDefault.util.assertEqual", "packages/core/src/util::assertEqual")
	assertResolvedTarget(t, mainRes, "mini.miniNumber", "packages/core/src/mini/index::miniNumber")
	assertResolvedTarget(t, mainRes, "getLocale", "packages/core/src/locales/en::getLocale")
}

func TestTSZodPatternsNamespaceClassFieldsFluentAndCallbacks(t *testing.T) {
	repoDir := t.TempDir()

	_, resByFile := runTSFilesTestHelper(t, repoDir, map[string]string{
		"src/errorUtil.ts": `export namespace errorUtil {
  export function toString(msg?: unknown): string {
    return String(msg ?? "");
  }
}
`,
		"src/doc.ts": `export class Doc {
  write(text: string): void {}
  indented(cb: (d: Doc) => void): void {
    cb(this);
  }
}
`,
		"src/core.ts": `export interface $constructor<T> {
  new (...args: unknown[]): T;
  init(inst: T, def: Record<string, unknown>): void;
}

export function $constructor<T>(name: string, initializer: (inst: T, def: Record<string, unknown>) => void): $constructor<T> {
  function init(inst: T, def: Record<string, unknown>): void {
    initializer(inst, def);
  }
  return { init } as unknown as $constructor<T>;
}
`,
		"src/schemas.ts": `import { $constructor } from "./core";

export interface Issue {
  maximum: number;
}

export interface Context {
  addIssue(msg: string): void;
}

export class ZodType {
  min(n: number): this {
    return this;
  }
  default(val: string): this;
  default(val: () => string): this;
  default(val: string | (() => string)): this {
    return this;
  }
  parse(input: unknown): string {
    return String(input);
  }
}

export class ZodString extends ZodType {
  static create = (): ZodString => {
    return new ZodString();
  };
}

export const stringType = ZodString.create;

export interface ZodDate {
  check(fn: () => void): void;
}

export const ZodDate: $constructor<ZodDate> = $constructor<ZodDate>("ZodDate", (inst, def) => {
  inst.check(() => {});
});

export function preprocess(fn: (val: unknown, ctx: Context) => unknown): void {}

export function setErrorMap(cb: (issue: Issue) => string): void {}

export function string(): ZodString {
  return stringType();
}
`,
		"src/consumer.ts": `import { errorUtil } from "./errorUtil";
import { Doc } from "./doc";
import { string, preprocess, setErrorMap } from "./schemas";

export function testAll(): void {
  errorUtil.toString("oops");

  const doc = new Doc();
  doc.indented((d) => {
    d.write("line");
  });

  string().min(3).default("abc").parse(123);

  preprocess((val, ctx) => {
    ctx.addIssue("invalid");
    return val;
  });

  setErrorMap((issue) => {
    return issue.maximum.toString();
  });
}
`,
	})

	schemasRes := resByFile["src/schemas.ts"]
	if schemasRes == nil {
		t.Fatalf("missing resolution for src/schemas.ts")
	}
	assertResolvedTarget(t, schemasRes, "stringType", "src/schemas::ZodString::create")
	assertResolvedTarget(t, schemasRes, "inst.check", "src/schemas::ZodDate::check")

	consumerRes := resByFile["src/consumer.ts"]
	if consumerRes == nil {
		t.Fatalf("missing resolution for src/consumer.ts")
	}
	assertResolvedTarget(t, consumerRes, "errorUtil.toString", "src/errorUtil::errorUtil::toString")
	assertResolvedTarget(t, consumerRes, "d.write", "src/doc::Doc::write")
	assertResolvedTarget(t, consumerRes, "string().min", "src/schemas::ZodType::min")
	assertResolvedTarget(t, consumerRes, `string().min(3).default`, "src/schemas::ZodType::default")
	assertResolvedTarget(t, consumerRes, `string().min(3).default("abc").parse`, "src/schemas::ZodType::parse")
	assertResolvedTarget(t, consumerRes, "ctx.addIssue", "src/schemas::Context::addIssue")
	assertExternalCall(t, consumerRes, "issue.maximum.toString")
}

func TestTSExternalsRegexVitestWebBuiltinsAndArrays(t *testing.T) {
	repoDir := t.TempDir()

	_, resByFile := runTSFilesTestHelper(t, repoDir, map[string]string{
		"src/spec.ts": `import { expectTypeOf } from "vitest";

class Item {
  validate(): boolean {
    return true;
  }
}

export function checkAll(): void {
  /^[A-Z]/.test("Hello");
  expectTypeOf<string>().toEqualTypeOf("Hello");

  const f = new File([], "note.txt");
  f.text();

  const items: Item[] = [new Item()];
  const hit: Item | undefined = items.find((item) => item !== null);
  hit?.validate();
}
`,
	})

	specRes := resByFile["src/spec.ts"]
	if specRes == nil {
		t.Fatalf("missing resolution for src/spec.ts")
	}

	assertExternalCall(t, specRes, `/^[A-Z]/.test`)
	assertExternalCall(t, specRes, `expectTypeOf<string>().toEqualTypeOf`)
	assertExternalCall(t, specRes, `f.text`)
	assertExternalCall(t, specRes, `items.find`)
	assertResolvedTarget(t, specRes, "hit?.validate", "src/spec::Item::validate")
}
