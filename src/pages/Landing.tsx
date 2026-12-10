import type { Go, PageProps } from "../types"
import { microsoftStoreUrl, repositoryUrl } from "../types"
import { Footer, Header } from "../components/layout"
import { Button, ComingSoonNotice, Icon, Logo } from "../components/ui"
import { lobbies } from "../sample-data"

function MiniDashboard({ go }: { go: Go }) {
  return (
    <div className="mini-dashboard">
      <div className="mini-side">
        <Logo onDark />
        <span className="active">
          <Icon name="data" /> Data
        </span>
        <span>
          <Icon name="realtime" /> Realtime
        </span>
        <span>
          <Icon name="rules" /> Rules
        </span>
      </div>
      <div className="mini-main">
        <div className="mini-head">
          <div>
            <small>LOCAL PREVIEW</small>
            <h3>lobbies</h3>
          </div>
          <Button tone="primary" onClick={() => go("dashboard")}>
            <Icon name="plus" /> Add lobby
          </Button>
        </div>
        <div className="mini-tabs">
          <b>Table</b>
          <span>JSON</span>
          <span>Vibes</span>
        </div>
        <div className="mini-table">
          <div>
            <b>TYPE</b>
            <b>LOBBY</b>
            <b>STORAGE</b>
          </div>
          {lobbies.slice(0, 3).map((lobby) => (
            <div key={lobby.name}>
              <span>Sample</span>
              <strong>{lobby.name}</strong>
              <span>Local file</span>
            </div>
          ))}
        </div>
        <div className="code-strip">
          <span>await db</span>.createYap(lobby.id, <b>"welcome"</b>, data);
        </div>
      </div>
    </div>
  )
}

const proofPoints = [
  ["AES 256 GCM encryption", "The project file stays unreadable without the passphrase."],
  ["Go, Python and Node SDKs", "Build local apps without running a database server."],
  ["Rizzbase Studio", "Live in the Microsoft Store for opening and managing projects."],
  ["Published benchmarks", "The method and results are open in the repository."],
]

const developerAnswers = [
  [
    "data",
    "What type of database is it?",
    "NoSQL and document oriented. A project holds records, with no tables and no SQL query language to learn.",
  ],
  [
    "realtime",
    "What workload fits it?",
    "Transaction work inside apps. Rizzbase is built for fast single record writes and reads, private local data, and software that must keep working without a connection. It is not built for heavy analytics or a shared live database with many users changing the same records at once.",
  ],
  [
    "rules",
    "How do indexes work with encryption?",
    "The engine supports optional scalar field indexes. It builds them from decrypted records, then stores the index catalog in an encrypted sidecar protected by the same passphrase. Indexed values are not left readable on disk. Queries still scan rather than seek directly, and that limit stays visible until the engine changes.",
  ],
  [
    "clock",
    "How fast is it?",
    "On the recorded Linux reference host with 2 virtual CPUs, 1,000 small records opened in 135 ms, answered a filtered and ordered query page in 137 ms, and updated one record in 282 ms at the engine core level. At 20,000 small records, the encrypted project was about 44 MB, opening took 446 ms, the query page took 570 ms, and one update took 1,175 ms. V1 still reads or rewrites the complete encrypted project, so cost grows with project size.",
  ],
  [
    "rules",
    "What happens if the passphrase is lost?",
    "The data cannot be recovered without the passphrase. There is no backdoor, master key or reset button. Keep the passphrase in a password manager or on paper kept somewhere private, and keep a copy of the encrypted file beyond the working device.",
  ],
  [
    "check",
    "How private is user data?",
    "In local use, Rizzbase needs no account and no server, so project data stays on the user device. The file is encrypted with AES 256 GCM, using a key derived from the passphrase through 600,000 rounds of PBKDF2. Encryption cannot protect against a weak passphrase, malware, or someone using the device while the project is unlocked.",
  ],
  [
    "users",
    "Where does it fit?",
    "Personal finance records, health notes, school and business records, field data collection, point of sale and inventory tools in places with weak internet, desktop software, game saves, and developer tools holding sensitive project data.",
  ],
]

export default function Landing({ theme, toggle, go }: PageProps) {
  return (
    <>
      <ComingSoonNotice message="Web preview only: these dashboard screens use sample data. Use Rizzbase Studio (the Wails desktop app) or an official SDK to work with local .rizz Projects. See Docs → Studio and Installation." />
      <Header theme={theme} toggle={toggle} go={go} />
      <main className="landing">
        <section className="hero">
          <div className="hero-copy">
            <div className="label">
              <i /> LOCAL FIRST ENCRYPTED DATABASE
            </div>
            <h1 className="hero-title">
              The database that <span>never phones home.</span>
            </h1>
            <p>
              One encrypted file per project on the owner’s device. No server
              or account is required for local use. Build with Go, Python or
              Node.
            </p>
            <div className="button-row">
              <a
                className="btn"
                href="https://www.npmjs.com/package/rizzbase"
                target="_blank"
                rel="noreferrer"
              >
                GET THE SDK <Icon name="arrow" />
              </a>
              <button
                className="btn secondary"
                onClick={() =>
                  document
                    .getElementById("developer-answers")
                    ?.scrollIntoView({ behavior: "smooth" })
                }
              >
                READ THE DEVELOPER ANSWERS <Icon name="arrow" />
              </button>
            </div>
          </div>
          <div className="hero-product">
            <div className="burst">✦</div>
            <div className="live-sticker">● UI PREVIEW</div>
            <MiniDashboard go={go} />
            <div className="install">
              V1 STABLE · V2 PREVIEW <b>GO + NODE + PYTHON</b>
            </div>
          </div>
        </section>

        <section className="proof-strip" aria-label="Rizzbase proof points">
          {proofPoints.map(([title, detail]) => (
            <div key={title}>
              {title}
              <span>{detail}</span>
            </div>
          ))}
        </section>

        <section className="feature-section" id="developer-answers">
          <div className="section-title">
            <span>[ DEVELOPER ANSWERS ]</span>
            <h2>
              The technical
              <br />
              answers.
            </h2>
          </div>
          <div className="feature-grid answer-grid">
            {developerAnswers.map(([icon, title, copy]) => (
              <article className="feature-card" key={title}>
                <div>
                  <span>
                    <Icon name={icon} />
                  </span>
                </div>
                <h3>{title}</h3>
                <p>{copy}</p>
              </article>
            ))}
          </div>
        </section>

        <section className="big-banner">
          <div className="closing-copy">
            <small>LOCAL FIRST ENCRYPTED DATABASE</small>
            <h2>
              Your project. Your device. <span>Your keys.</span>
            </h2>
            <p>
              Start with the SDK, inspect a project in Studio, and read the
              limits before you trust the database with real data.
            </p>
          </div>
          <div className="closing-actions">
            <a
              className="btn primary"
              href="https://www.npmjs.com/package/rizzbase"
              target="_blank"
              rel="noreferrer"
            >
              GET THE SDK <Icon name="arrow" />
            </a>
            <a
              className="btn plain"
              href={repositoryUrl}
              target="_blank"
              rel="noreferrer"
            >
              <Icon name="github" /> VIEW ON GITHUB
            </a>
            <a
              className="btn dark"
              href={microsoftStoreUrl}
              target="_blank"
              rel="noreferrer"
            >
              <Icon name="microsoft" /> GET STUDIO
            </a>
          </div>
        </section>
      </main>
      <Footer go={go} />
    </>
  )
}
