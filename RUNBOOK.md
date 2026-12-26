# Runbook

One maintainer, often on a phone. Each section starts with the fastest step
that contains the problem; fix the cause afterwards. Log every incident in
[INCIDENTS.md](INCIDENTS.md) with the times it was introduced, detected and
contained.

## Tools you can use from a phone

| Lever | Effect | How | Delay |
|---|---|---|---|
| Kill switch file | Hide a job, company or apply host; or maintenance mode | Edit `killswitch.json` in the `openintern-ops` repo in the GitHub app | ≤ 10 min on pages, ≤ 11 min on the API (5 for GitHub's copy of the file, 5 until the site reads it again, 1 for cached API answers) |
| `OPENINTERN_MAINTENANCE=1` | Whole site and API answer 503 (status stays up) | Vercel → Settings → Environment Variables, then Redeploy | ~2 min |
| `JOBS_DUMP_URL` | Serve a known-good snapshot instead of `dump-latest` | Set to `https://github.com/dnexdev/openintern/releases/download/dump-YYYY-MM-DD/jobs.json`, then Redeploy | ~2 min |
| Disable Ingest / Dump | Stop new data | Actions → workflow → ⋯ → Disable workflow | immediate |
| Instant rollback | Previous production deploy | Vercel → Deployments → ⋯ → Promote | ~1 min |

The kill switch is off until `OPENINTERN_KILL_SWITCH_URL` is set on the
Vercel project (see "Connecting the kill switch" below). While it is unset,
editing a kill switch file changes nothing: use the delist list.

Kill switch format (`OPENINTERN_KILL_SWITCH_URL` points at the raw file):

```json
{ "jobs": ["<job uuid>"], "companies": ["<slug>"], "hosts": ["evil.example"],
  "maintenance": false, "message": "optional text for the maintenance page" }
```

The file must be one JSON object with only these five keys, spelt as above:
`jobs`, `companies` and `hosts` are lists of strings, `maintenance` is `true`
or `false`, `message` is a string. Leave a key out or give it an empty list to
hide nothing; `{}` is a valid file. `docs/killswitch.example.json` is a copy
to start from.

- A file the site cannot read or that breaks these rules (a list in place of
  the object, a misspelt key, `null`, a trailing comma) is refused. The last
  good copy stays in force and the site asks again every 30 seconds.
- A newly started instance has no last good copy. Until it reads a good file
  the whole site and API answer 503, and `/api/v1/status` says
  `Kill switch unavailable`. Fix the file, or remove the variable and
  redeploy to run without a kill switch.
- After every edit, open the raw URL and `/api/v1/status`.

Entries that must outlive the kill switch go in the delist list,
`internal/registry/delisted.go` (needs a PR and a deploy).

## Delisting a job (works without the kill switch)

1. Find the job id: it is the `id` in `/api/v1/jobs?q=<title>`, and the
   job page URL ends in its first eight characters.
2. In `internal/registry/delisted.go` add one line to the list, the id and
   the reason:
   `{"<job uuid>", "#<issue> <company> <title>: <why>, <date>"},`
   In the GitHub app or on the web: open the file, edit, commit to a new
   branch, open the pull request.
3. Merge once the checks pass. No other file has to change.
4. About 2 minutes after the merge the deploy is live and the job is gone
   from the site, the sitemap and the API. Check that
   `/api/v1/jobs/<job uuid>` answers 404.
5. The public dump still carries it until the next Dump run. To replace it
   now: Actions → Dump → Run workflow. The new dump drops the job and names
   it in `denylist.json` for mirrors.

## Phishing or scam listing

1. Hide it. With the kill switch connected: add the job id, and the company
   or apply host if more than one listing is affected. Without it: delist
   every listing of the company (above, one line each in the same pull
   request; gone about 2 minutes after the merge). If there are too many to
   list, set `OPENINTERN_MAINTENANCE=1` until step 2 has taken effect.
   `active: false` stops the source; it does not hide anything now.
2. Check how the link got in: the company's entry in `data/companies/*.yaml`
   (who added the board token, was the employer verified?) and its rows in
   `data/apply-hosts.tsv`. Most apply hosts are derived from the entry's
   `ats` and `board_token`, so deleting a row from the table does not block
   them. To stop the source, set the entry `active: false` or remove it: the
   next Ingest run retires every job of that company, the Dump run after it
   drops them, and the site loads a new dump within the hour. Left alone that
   can take a day. To shorten it: Actions → Ingest → Run workflow (about half
   an hour; Dump follows by itself), then Redeploy on Vercel so the site
   loads the new dump at once. Delete the table row as well if the host was
   added by hand.
3. Delist the job ids (above) so they stay down in the next dump and for
   mirrors (`denylist.json`).
4. If a published dump already carries the listing, delete the dated
   snapshots that have it
   (`gh release delete dump-YYYY-MM-DD --cleanup-tag --yes`, or Releases →
   the snapshot → Delete in the GitHub app), then run Dump by hand so
   `dump-latest` is replaced.
5. Log it in INCIDENTS.md.

## Bad data (wrong, stale or missing listings at scale)

1. If the latest dump is wrong, pin `JOBS_DUMP_URL` to the last good dated
   snapshot.
2. The circuit breaker holds releases that swing more than 10% overall or 15%
   (and more than 10 jobs) per ATS. If a real change was held, approve it in
   `data/expected-delta.json` with a reason and an expiry.
3. Fix the adapter or classifier; let the next run publish.

## Account compromise (GitHub, Vercel, Google)

1. From another device: change the password, revoke sessions, revoke tokens
   (GitHub → Settings → Applications and Developer settings; Vercel → Tokens).
2. Maintenance mode if anything was published.
3. Audit: GitHub security log, recent pushes to `main`, releases, rulesets,
   Actions secrets; Vercel deployments and environment variables.
4. Rotate deploy keys and any remaining Actions/Vercel secrets.

## API or site down

1. `GET /api/v1/status`: 503 "stale" means the dump is over 30 hours old (see
   below); "down" means the dump can't be fetched.
2. Vercel status and deployment logs (Hobby keeps 1 hour).
3. Roll back the last deploy if it started with it.

## Stale dump (status 503 "stale")

1. Actions → Ingest and Dump: did they run? GitHub disables scheduled
   workflows after 60 days without repository activity; re-enable them.
2. A held dump-gate run says why; approve or fix, then run Dump by hand.
3. Confirm `vars.OPENINTERN_STATE_REPO` is readable and the last Ingest
   `publish-state` job succeeded.

## Compromised action, package or toolchain

1. Disable the affected workflows.
2. Pin to the last good SHA or version; check `go.mod` and workflow diffs and the
   Bend sha256 in `ci.yml`.
3. Treat secrets the job could read as leaked: rotate them.
4. Check releases and `main` for unexpected changes since the compromise.

## Takedown request

Act only on requests from the company's own domain (see DATA.md).

1. One listing: delist the job (see "Delisting a job"). The whole company:
   set it `active: false` in its `data/companies/*.yaml` entry, or remove the
   entry. This is not immediate: the next Ingest run retires all its jobs,
   the Dump run after it drops them, and the site loads a new dump within the
   hour, so left alone the listings can stay up for a day. To shorten it:
   Actions → Ingest → Run workflow (about half an hour; Dump follows by
   itself), then Redeploy on Vercel. To hide them sooner than that, delist
   the listings as well. If that moves the dump's total by more than 10%, the dump gate holds
   the release until the change is approved in `data/expected-delta.json`.
   With the kill switch connected, use it first for the minutes in between.
2. Delete dated snapshots that carry it
   (`gh release delete dump-YYYY-MM-DD --cleanup-tag --yes`) and run Dump by
   hand.
3. Log it in INCIDENTS.md (date, requester domain, what was removed).

## Connecting the kill switch

Done once, by the maintainer. Until then the kill switch row in the table
above does nothing.

1. Create a repository for the file (the table calls it `openintern-ops`) and
   add `killswitch.json` with the contents of `docs/killswitch.example.json`.
   The site fetches it without credentials, so the raw URL must be readable
   without signing in. That makes the file public: anyone can read which
   jobs, companies and hosts are hidden, and the maintenance message. Put
   nothing in it that should stay private.
2. Open the raw URL in a browser and check it shows the file:
   `https://raw.githubusercontent.com/<owner>/openintern-ops/main/killswitch.json`.
3. Vercel → Settings → Environment Variables: set
   `OPENINTERN_KILL_SWITCH_URL` to that URL for Production, then Redeploy.
4. Open `/api/v1/status`. `Kill switch unavailable` means the site cannot
   read the file: the site is down until the URL or the file is fixed or the
   variable is removed.
5. Drill it: add a job id to `jobs`, wait for the delay in the table, check
   `/api/v1/jobs/<job uuid>` answers 404, then take the id out again.

## Freeze periods (Dec 16 – Jan 4, Jul 15 – Dec 15)

Held items stay held (fail closed); one digest issue collects them. Before a
freeze, drill the phone-only steps above once and confirm the uptime monitor
pages the phone.
