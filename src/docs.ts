import { marked } from "marked";
import overview from "../docs/overview.md?raw";
import installation from "../docs/installation.md?raw";
import cli from "../docs/cli.md?raw";
import nodeSdk from "../docs/node-sdk.md?raw";
import goSdk from "../docs/go-sdk.md?raw";
import pythonSdk from "../python/README.md?raw";
import sdks from "../docs/sdks.md?raw";
import events from "../docs/events.md?raw";
import security from "../docs/security.md?raw";
import studio from "../docs/studio.md?raw";
import formatV1 from "../docs/format-v1.md?raw";
import formatV2 from "../docs/format-v2.md?raw";
import projectScaling from "../docs/project-size-scaling.md?raw";

export interface DocEntry {
  slug: string;
  title: string;
  kicker: string;
  blurb: string;
  badge: string;
  markdown: string;
}

export const docs: DocEntry[] = [
  {
    slug: "overview",
    title: "What is Rizzbase?",
    kicker: "START HERE",
    blurb: "Local-first model, vocabulary, data flow.",
    badge: "CORE",
    markdown: overview,
  },
  {
    slug: "installation",
    title: "Install the binary",
    kicker: "MANUAL SETUP",
    blurb: "Installers, verified binaries, and SDK engine discovery.",
    badge: "LINUX · MAC · WIN",
    markdown: installation,
  },
  {
    slug: "studio",
    title: "Rizzbase Studio",
    kicker: "DESKTOP WORKSPACE",
    blurb: "Create, open, restore, and migrate local Projects.",
    badge: "WAILS",
    markdown: studio,
  },
  {
    slug: "cli",
    title: "CLI + engine reference",
    kicker: "SOURCE OF TRUTH",
    blurb: "Every operation, request shape, errors.",
    badge: "ENGINE API",
    markdown: cli,
  },
  {
    slug: "go-sdk",
    title: "Go SDK",
    kicker: "OFFICIAL GO",
    blurb: "Use the engine-native Go API directly.",
    badge: "GO",
    markdown: goSdk,
  },
  {
    slug: "node-sdk",
    title: "Node.js SDK",
    kicker: "NODE SDK",
    blurb: "Install, quickstart, full API.",
    badge: "NPM",
    markdown: nodeSdk,
  },
  {
    slug: "python-sdk",
    title: "Python SDK",
    kicker: "PYTHON SDK",
    blurb: "Install Python, set up the engine, and run a quickstart.",
    badge: "PYTHON",
    markdown: pythonSdk,
  },
  {
    slug: "events",
    title: "Append-only Events",
    kicker: "LOCAL ACTIVITY STREAM",
    blurb: "Append, filter, and page analytics or logs locally.",
    badge: "EVENTS",
    markdown: events,
  },
  {
    slug: "format-v1",
    title: "V1 storage format",
    kicker: "SINGLE-FILE FORMAT",
    blurb: "Encrypted envelope and backward-compatible Project document.",
    badge: "FORMAT V1",
    markdown: formatV1,
  },
  {
    slug: "format-v2",
    title: "V2 storage format",
    kicker: "PAGED FORMAT · PREVIEW",
    blurb: "Encrypted pages, manifest publication, and recovery semantics.",
    badge: "FORMAT V2",
    markdown: formatV2,
  },
  {
    slug: "project-scaling",
    title: "Project scaling",
    kicker: "MEASUREMENTS + GATES",
    blurb: "V2 resource measurements, tested limits, and work remaining.",
    badge: "BENCHMARKS",
    markdown: projectScaling,
  },
  {
    slug: "sdks",
    title: "SDKs in other languages",
    kicker: "PYTHON + BEYOND",
    blurb: "Supported SDKs and the shared engine protocol.",
    badge: "GO · NODE · PY",
    markdown: sdks,
  },
  {
    slug: "security",
    title: "Security and limits",
    kicker: "READ ONCE",
    blurb: "Passphrase, encryption, recovery, and format limits.",
    badge: "MUST READ",
    markdown: security,
  },
];

marked.setOptions({ gfm: true, breaks: false });

export function renderDoc(markdown: string): string {
  return marked.parse(markdown, { async: false }) as string;
}
