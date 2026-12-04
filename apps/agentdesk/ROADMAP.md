# agentdesk roadmap

Vision: "Salesforce + LinkedIn + ChatGPT + Bloomberg for football agents". One
workspace where an agent manages every player, opportunity, negotiation and
relationship.

## v0.1 (this release)

| Area | What ships |
|---|---|
| CRM | Players, clubs (league, budget tier, needs), contacts with warmth and last contact, representation agreements |
| 1. Transfer window copilot | Club signals (injuries, coaching changes, budgets, needs, departures); rule-based matching of club needs to your players, ranked with reasons and the warmest contact; Claude-written morning brief; one-click pitch drafts; paste any news text and Claude extracts signals |
| 2. Deal room | Side-by-side offer comparison, guaranteed and max package, commission worked out per offer against the FFAR cap, rule-based red flags, Claude clause-by-clause review with counter-proposals |
| 5. Compliance autopilot | Licence and CPD tracking, agreement expiry and renewal window, two-year maximum term, minors and guardian consent, upload to the FIFA Agent Platform, live deal without an active agreement, signed deal not yet declared, fee caps (advisory), dual representation |
| 3. Market value tracker (started) | Every player keeps a value history; trend line and % change on the Players tab |

## Next

1. **Market value tracker, full**: scheduled value and form feeds, alerts when value moves more than a set %, Bloomberg-style chart per player.
2. **Relationship graph**: who you know at each club, interaction log, "who can introduce me" paths across contacts.
3. **Player portal**: player-facing mobile view of contracts, schedule, sponsor deals and wellbeing check-ins (needs multi-user auth).
4. **Instant highlight dossiers**: branded PDF per player and target club with stats, clip links and a tailored pitch.
5. **Copilot automation**: a nightly job that pulls news feeds and writes the brief before the agent wakes up (launchit cron or a scheduled Claude agent).
6. **Platform**: Postgres store (launchit one-click `postgres`), multi-user agencies with roles, audit log, document storage for contracts.

## Known guesses to verify

* FFAR rules encoded in `compliance/` and `deals/` are written from the published 2023 text: 14 days to upload an agreement, two-year maximum term, fee caps of 3/5/6/10/10%. FIFA has suspended the fee caps pending litigation, so they are advisory by default (`FEE_CAPS_ENFORCED=1` makes them blocking). National rules (e.g. the FA's) differ. Have counsel review before relying on them.
* The USD 200,000 cap threshold is approximated as €185,000 (`FEE_CAP_THRESHOLD_EUR`).
* Commission base (gross remuneration over the contract, or transfer fee for the releasing club) is a simplification of how fees are invoiced in practice.
