# agentdesk

An AI workspace for football agents, hosted on launchit. Manage players,
clubs and contacts; get a daily transfer-window brief with matched
opportunities and pitch drafts; compare offers in a deal room; and let the
compliance autopilot watch FIFA agent rules and deadlines.

See [ROADMAP.md](ROADMAP.md) for what ships in this version and what comes next.

## Run locally

```sh
cd apps/agentdesk
make test
make run              # http://localhost:8090, fictional demo data in ./data
```

AI features use Claude (default model `claude-opus-5-5`). Without a key the
app still works: the brief becomes a rule-based summary and pitches use a
template.

## Configuration

| Variable | Default | Meaning |
|---|---|---|
| `PORT` | `8080` | HTTP port |
| `DATA_DIR` | `/data` | Where `agentdesk.json` lives; mount a launchit volume here |
| `AGENTDESK_PASSWORD` | (none) | Basic-auth password for the whole UI and API. Set it in production. |
| `ANTHROPIC_API_KEY` | (none) | Turns on the morning brief, pitch drafts, offer reviews and news extraction |
| `AGENTDESK_MODEL` | `claude-opus-5-5` | Claude model id |
| `AGENTDESK_SEED` | `1` | Load fictional demo data into an empty store; `0` to start blank |
| `AGENTDESK_MEMORY` | `0` | `1` keeps data in memory only (testing) |
| `FEE_CAP_THRESHOLD_EUR` | `185000` | Euro stand-in for the FFAR USD 200,000 threshold |
| `FEE_CAPS_ENFORCED` | `0` | `1` turns fee-cap breaches from warnings into critical alerts |

## Deploy on launchit

From the repository root, against your launchit server:

```sh
launchit volumes create agentdesk-data
launchit deploy agentdesk --dir apps/agentdesk --port 8080
launchit apps update agentdesk --volume agentdesk-data:/data --health /healthz --domain agents.example.com
launchit env agentdesk set AGENTDESK_PASSWORD=change-me ANTHROPIC_API_KEY=sk-ant-...
```

Run a single replica: the v0.1 store is one JSON file on the volume. Take
volume snapshots (`launchit snapshots agentdesk-data create`) for backups.

## Layout

| Package | Role |
|---|---|
| `model` | Data types (money in whole euros) |
| `store` | In-memory store with atomic JSON snapshots |
| `copilot` | Matches club needs and news signals to players |
| `deals` | Offer analysis, commission, fee caps, red flags |
| `compliance` | FFAR rule checks (licence, agreements, filings, fees) |
| `ai` | Claude calls: brief, pitch, offer review, signal extraction |
| `web` | JSON API and the embedded single-page UI |
| `seed` | Fictional demo data |

The FIFA rules encoded here are a starting point, not legal advice. See
"Known guesses to verify" in the roadmap.
