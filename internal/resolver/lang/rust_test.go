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

func TestParseCargoTOML(t *testing.T) {
	dir := t.TempDir()
	cargo := `[package]
name = "acme-orders"
version = "0.1.0"
`
	if err := os.WriteFile(filepath.Join(dir, "Cargo.toml"), []byte(cargo), 0o600); err != nil {
		t.Fatalf("WriteFile Cargo.toml failed: %v", err)
	}
	info, err := resolverlang.ParseCargoTOML(dir)
	if err != nil {
		t.Fatalf("ParseCargoTOML failed: %v", err)
	}
	if info.PackageName != "acme-orders" || info.CrateIdent != "acme_orders" {
		t.Fatalf("unexpected CargoInfo: %+v", info)
	}
}

func TestRustResolverCrateModulesAndTraits(t *testing.T) {
	repoDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(repoDir, "Cargo.toml"), []byte("[package]\nname = \"acme-orders\"\nversion = \"0.1.0\"\n"), 0o600); err != nil {
		t.Fatalf("WriteFile Cargo.toml failed: %v", err)
	}

	mgr, err := treesitter.NewManager()
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer mgr.Close()

	reg := parser.NewRegistry()
	if _, err := parserlang.RegisterRust(reg, mgr); err != nil {
		t.Fatalf("RegisterRust failed: %v", err)
	}
	coord, err := parser.NewCoordinator(reg, parser.CoordinatorConfig{DeterministicSort: true})
	if err != nil {
		t.Fatalf("NewCoordinator failed: %v", err)
	}

	batch, err := coord.ParseFiles(context.Background(), []parser.FileInput{
		{
			Path: "src/lib.rs",
			Source: []byte(`pub mod store;
pub mod service;

pub use crate::store::MemoryRepo;
`),
		},
		{
			Path: "src/store/mod.rs",
			Source: []byte(`pub mod repo;
pub use self::repo::MemoryRepo;
`),
		},
		{
			Path: "src/store/repo.rs",
			Source: []byte(`pub trait Repository {
    fn save(&self, id: &str);
}

pub struct MemoryRepo;

impl MemoryRepo {
    pub fn new() -> Self {
        MemoryRepo
    }
}

impl Repository for MemoryRepo {
    fn save(&self, id: &str) {
        std::mem::drop(id);
    }
}
`),
		},
		{
			Path: "src/service.rs",
			Source: []byte(`use acme_orders::MemoryRepo;
use crate::store::repo::Repository;

pub fn audit_log(msg: &str) {
    println!("{}", msg);
}

pub struct OrderService {
    repo: MemoryRepo,
}

impl OrderService {
    pub fn new(repo: MemoryRepo) -> Self {
        OrderService { repo }
    }

    pub fn process(&self, id: &str) {
        self.repo.save(id);
        self.notify(id);
    }

    fn notify(&self, id: &str) {
        audit_log(id);
    }
}

pub fn build_repo() -> Result<Box<MemoryRepo>, &'static str> {
    Ok(Box::new(MemoryRepo::new()))
}

pub fn run_once() {
    let repo = MemoryRepo::new();
    let svc = OrderService::new(repo);
    svc.process("ord-1");
    let boxed = build_repo();
    boxed.save("ord-2");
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
	resReg.MustRegister(resolverlang.NewRustResolver())

	var serviceRes *resolver.FileResolution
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
			if pf.Path == "src/service.rs" {
				serviceRes = fr
			}
		}
	})

	if serviceRes == nil {
		t.Fatalf("missing resolution for src/service.rs")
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
		{"src::store::repo::MemoryRepo::save", resolver.TierReceiverType, "trait impl method self.repo.save()"},
		{"src::service::OrderService::notify", resolver.TierSelf, "self.notify()"},
		{"src::service::audit_log", resolver.TierLocal, "same-file audit_log()"},
		{"src::store::repo::MemoryRepo::new", resolver.TierQualifiedImport, "re-exported MemoryRepo::new()"},
		{"src::service::OrderService::new", resolver.TierLocal, "OrderService::new()"},
		{"src::service::OrderService::process", resolver.TierReceiverType, "svc.process()"},
		{"src::service::build_repo", resolver.TierLocal, "local build_repo()"},
	}
	for _, chk := range checks {
		if !hasResolved(serviceRes, chk.target, chk.tier) {
			t.Errorf("service.rs missing %s (%s @ tier %s); resolved=%+v unresolved=%+v",
				chk.desc, chk.target, chk.tier, serviceRes.Resolved, serviceRes.Unresolved)
		}
	}

	// Verify println! classified as CallStatusExternal macro.
	var sawMacroExt bool
	for _, uc := range serviceRes.Unresolved {
		if uc.CalleeExpr == "println!" && uc.Status == graph.CallStatusExternal {
			sawMacroExt = true
		}
	}
	if !sawMacroExt {
		t.Fatalf("expected println! macro classified as CallStatusExternal; unresolved=%+v", serviceRes.Unresolved)
	}
}

func TestRustResolverIntegrationCratePathReexportsTraitsAndStdExternal(t *testing.T) {
	repoDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(repoDir, "Cargo.toml"), []byte("[package]\nname = \"my-bytes\"\nversion = \"0.1.0\"\n"), 0o600); err != nil {
		t.Fatalf("WriteFile Cargo.toml failed: %v", err)
	}

	mgr, err := treesitter.NewManager()
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer mgr.Close()

	reg := parser.NewRegistry()
	if _, err := parserlang.RegisterRust(reg, mgr); err != nil {
		t.Fatalf("RegisterRust failed: %v", err)
	}
	coord, err := parser.NewCoordinator(reg, parser.CoordinatorConfig{DeterministicSort: true})
	if err != nil {
		t.Fatalf("NewCoordinator failed: %v", err)
	}

	batch, err := coord.ParseFiles(context.Background(), []parser.FileInput{
		{
			Path: "src/lib.rs",
			Source: []byte(`pub mod buf;
pub mod data;
pub use self::buf::BufTrait;
pub use crate::data::MyBuf;
pub fn crate_helper() {}
`),
		},
		{
			Path: "src/buf.rs",
			Source: []byte(`pub trait BufTrait {
    fn remaining(&self) -> usize;
    fn default_take(&self) -> usize {
        self.remaining()
    }
}

impl BufTrait for &[u8] {
    fn remaining(&self) -> usize {
        self.len()
    }
}
`),
		},
		{
			Path: "src/data.rs",
			Source: []byte(`use core::{cmp, mem::ManuallyDrop};
use core::ops::Deref;
use crate::buf::BufTrait;

pub struct MyBuf {
    ptr: *mut Node,
}

pub struct Node;
impl Node {
    pub fn is_unique(&self) -> bool { true }
}

impl Deref for MyBuf {
    type Target = [u8];
    fn deref(&self) -> &[u8] { &[] }
}

impl MyBuf {
    #[cfg(not(loom))]
    pub fn new() -> Self {
        crate::crate_helper();
        MyBuf { ptr: core::ptr::null_mut() }
    }

    #[cfg(loom)]
    pub fn new() -> Self {
        MyBuf { ptr: core::ptr::null_mut() }
    }

    pub fn from_static(_b: &'static [u8]) -> Self {
        MyBuf::new()
    }

    pub fn check_ptr(&self, shared: *mut Node) -> bool {
        let _raw = shared.cast();
        (*shared).is_unique()
    }
}

impl From<&'static [u8]> for MyBuf {
    fn from(s: &'static [u8]) -> Self {
        MyBuf::from_static(s)
    }
}

impl From<Vec<u8>> for MyBuf {
    fn from(_v: Vec<u8>) -> Self {
        MyBuf::new()
    }
}

impl BufTrait for MyBuf {
    fn remaining(&self) -> usize {
        let _ = ManuallyDrop::new(Vec::<u8>::new());
        cmp::min(1, 2)
    }
}
`),
		},
		{
			Path: "tests/test_my_bytes.rs",
			Source: []byte(`use my_bytes::{BufTrait, MyBuf};
use std::io::IoSlice;

fn make_with_shadow(buf: &[u8]) -> MyBuf {
    let mut buf = MyBuf::from(buf);
    let _ = buf.default_take();
    let _ = buf.as_ptr();
    buf
}

#[test]
fn integration_smoke() {
    let mut b = MyBuf::from(b"hi");
    let _ = (&mut b).default_take();
    let _ = b.remaining();
    let slice = &mut [0u8; 4];
    let _ = slice.remaining();
    let mut v = Vec::with_capacity(4);
    let _ = v.clone();
    let n: u16 = 42;
    let _ = n.to_le_bytes();
    let _ = IoSlice::new(b"x");
    let _ = <[u8] as PartialOrd<[u8]>>::partial_cmp(b"a", b"b");
    let _ = make_with_shadow(b"z");
    drop(v);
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
	resReg.MustRegister(resolverlang.NewRustResolver())

	resByFile := map[string]*resolver.FileResolution{}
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
			resByFile[pf.Path] = fr
			for _, uc := range fr.Unresolved {
				if uc.Status != graph.CallStatusExternal {
					t.Errorf("%s:%d unexpected non-external unresolved call %q (status=%v reason=%s)",
						uc.File, uc.Line, uc.CalleeExpr, uc.Status, uc.Reason)
				}
			}
		}
	})

	hasTarget := func(path, targetQName string) bool {
		fr := resByFile[path]
		if fr == nil {
			return false
		}
		for _, rcCall := range fr.Resolved {
			if rcCall.TargetQName == targetQName {
				return true
			}
		}
		return false
	}

	expected := []struct {
		file   string
		target string
	}{
		{"src/data.rs", "src::lib::crate_helper"},
		{"src/data.rs", "src::data::Node::is_unique"},
		{"tests/test_my_bytes.rs", "src::data::MyBuf::from"},
		{"tests/test_my_bytes.rs", "src::buf::BufTrait::default_take"},
		{"tests/test_my_bytes.rs", "src::data::MyBuf::remaining"},
		{"tests/test_my_bytes.rs", "src::buf::[u8]::remaining"},
		{"tests/test_my_bytes.rs", "tests::test_my_bytes::make_with_shadow"},
	}
	for _, exp := range expected {
		if !hasTarget(exp.file, exp.target) {
			t.Errorf("%s missing resolved target %s; resolved=%+v", exp.file, exp.target, resByFile[exp.file].Resolved)
		}
	}
}
