# catalog

[![ci](https://github.com/go-desktop/catalog/actions/workflows/ci.yml/badge.svg)](https://github.com/go-desktop/catalog/actions/workflows/ci.yml)
![coverage](https://img.shields.io/badge/coverage-100%25-brightgreen)
[![Go Reference](https://pkg.go.dev/badge/github.com/go-desktop/catalog.svg)](https://pkg.go.dev/github.com/go-desktop/catalog)
[![License](https://img.shields.io/badge/license-BSD--3--Clause-blue)](LICENSE)

**Generates the [go-desktop](https://go-desktop.github.io/) ecosystem map from the
live GitHub organisation list.** Pure Go, `CGO_ENABLED=0`, no dependencies.

## Why it exists

The map covers hundreds of organisations, and every one of them carries a
repository count, a landing-page link and a documentation link. Written by hand,
those numbers are wrong within a week — and a stale index is worse than no index,
because a reader concludes a capability does not exist and rebuilds it.

So the two halves are kept apart:

- **`families.json`** — the curated half. Which family an organisation belongs to,
  what its libraries are for, which names are reserved, which siblings are not Go.
  Prose, written by a person, reviewed as prose.
- **the GitHub API** — the countable half. How many public repositories hold code,
  whether a landing page and documentation are published.

Nothing countable is ever written into the curated file, and no prose is ever
inferred from the API.

## The check that matters

`Build` refuses to produce a catalogue when the two halves disagree:

| Disagreement | What it means |
| --- | --- |
| classified organisation does not exist | a name changed or an organisation was deleted |
| classified organisation holds no public code | its last library moved; it belongs in the reserved list |
| organisation holds public code but is in no family | **a new organisation nobody added to the index** |

The third is the one this tool is for. A new organisation is created long before
anyone remembers to index it, and an index that omits it silently is how a
capability gets built twice.

Organisations named `go-ruby-*` are the exception: there are nearly two hundred,
the name states which gem the organisation reimplements, so they are collected
automatically rather than listed by hand.

## Use

```sh
# read GitHub once (a few hundred requests, sequential on purpose)
catalog fetch -token-file ~/.github-token -out inventory.json

# reconcile the two inputs and print what the map contains
catalog check

# ask whether GitHub has moved since the map was generated (exit 3 if it has)
catalog drift -token-file ~/.github-token

# write the published files
catalog generate \
  -site    ../go-desktop.github.io \
  -docs    ../docs \
  -profile ../.github \
  -exclude-file ~/.go-desktop-retired
```

`fetch` is separate from `generate` so that a regeneration is reproducible from a
file, and so the slow, rate-limited step stays out of the loop being iterated on.
The saved inventory is sorted, so a re-fetch produces a diff only where GitHub
actually changed.

A request that fails in transit (including a connection reset while the body is
read) or with a 5xx status is retried twice, after 2 s and then 4 s. A 429, or a
403 carrying `Retry-After` (GitHub's secondary rate limit), is retried the same
way but waits as long as the header asks (seconds or an HTTP date, RFC 9110
§10.2.3), at most 60 s. Any other 4xx, and malformed JSON, is final, and a
cancelled context stops the wait at once. One slow answer out of a few hundred no
longer throws the whole read away. All the waiting of one run is capped at 10
minutes in total, after which the last error is returned, so a degraded server
cannot stretch the walk to hours. A 200 body is read up to 32 MiB; a larger one
is refused, and not retried.

Only public repositories are recorded. The inventory is published, so listing a
private one would publish its name, and the private fork GitHub creates for a
security advisory carries the advisory's identifier in its name. `check`,
`generate` and `drift` refuse an inventory that holds a private repository, with
a count per organisation and no name. Fetch it again to fix it.

## What reconciliation does not catch

The refusals above all fire on a rule being broken. A repository landing in an
organisation the map already names breaks no rule: every family still has its
organisations, every organisation still holds code, `check` is green, and the
only thing wrong is a number on a published page.

That is the commonest way this map goes stale, and it has happened twice. Once
the published site was two regenerations behind while everything was green. Once
an organisation and four repositories accumulated over ten days, and of the five
only the organisation would have been caught — the four repositories were
invisible until someone ran the tool by hand.

So `drift` compares against the saved inventory rather than re-running the rules,
and reconciles the fresh view as well:

```
$ catalog drift -token-file ~/.github-token
organisations not on the map (1):
  + go-remoteexec
repositories the map does not count (1):
  + go-xrkit/depth3d
pages published since, which the map still shows as absent (2):
  + go-gtk/docs
  + go-gtk/site

the fresh view does not reconcile:
  holds public code but is in no family: go-remoteexec
```

It compares what a reader sees: the `IsCode` repositories behind every count, and
the landing page and documentation site behind the two link cells. A repository
going private, or an organisation gaining a `brand` repository, is not a finding.
The page columns were added after the first pass missed them — six sites were
published, no count moved, and the map went on printing a dash in cells that had
become links. Exit status is **0** for no drift,
**3** for drift found, **1** for the tool failing. Those are three answers, not
two, because a scheduled job has to tell "the map is behind" from "the token
expired". **Build the binary to see it**: `go run` collapses every non-zero
status to 1 and prints `exit status 3` on stderr instead.

`.github/workflows/drift.yml` runs it every Monday and writes what it finds into
one issue, reopened and rewritten rather than filed again. It does not fail the
build: a red scheduled run is the signal nobody sees, since fleet sweeps filter
`event=schedule` to keep the noise down, and a real finding would be filtered out
with it. The job needs two repository secrets — `MAP_TOKEN`, which needs no more
than `read:org` (`/user/orgs` accepts it; listing an organisation's public
repositories needs no scope at all), and `MAP_RETIRED`, the retirement list,
which is a secret for the same reason it is not in this repository.

## What it writes

| File | Contents |
| --- | --- |
| `<site>/hugo.toml` | one array-of-tables entry per family, with each organisation's measured counts |
| `<site>/data/ecosystem.toml` | the gem organisations, the reserved names, the gem repository total |
| `<docs>/content/en/_index.md` | the documentation home page and its headline counts |
| `<docs>/content/en/families/<key>.md` | one documentation page per family |
| `<docs>/content/en/gems.md` | the alphabetical gem table |
| `<docs>/content/en/reserved.md` | reserved names and the siblings outside the map |
| `<profile>/profile/README.md` | the organisation profile |

Everything else on those sites — the layout, the capability lookup, the standards
page — is hand-written and never touched.

## The hand-written pages are read back

Never touching them is how they go stale. The capability lookup went on sending
readers to an organisation that had been archived and then retired from the map,
while every other check stayed green: nothing regenerates that page, so nothing
looked at it.

So `generate` reads back **every** page under the directories it writes into,
generated or not, and fails on a GitHub link that no longer resolves — a
repository that is gone, private or archived, or an organisation that has been
retired. An organisation the inventory does not know is left alone; it is
somebody else's.

Pass `-exclude-file` for the retirement check to mean anything: without the list,
a retired organisation is indistinguishable from an external one, which is
exactly how the dead link survived.

```sh
catalog generate -site ../go-desktop.github.io -docs ../docs -profile ../.github \
  -exclude-file ~/.go-desktop-retired
```

### A count has no 404

The same pass fails on a **stated total the map no longer holds**. `hugo.yaml`
said *"287 organisations and 564 public code repositories"* while
`content/en/_index.md`, generated from the same inventory, said 324 and 812 on
the same page — and that string is `<meta name="description">`, so the stale
pair was the one search results showed. The link check could not help: a count
has no 404.

⛔ **The obvious version of this check is wrong**, which is why it is narrow.
An integer before "organisations" matches nine strings across the three
surfaces: two stale, three correct-and-generated, and four that must never
fire — `195 gem organisations` (a correct **subset**), `116 repositories
holding a runner`, and two counts of the organisations that run Renovate (a
different population). Four false positives against two findings is a guard
that gets switched off. So two rules separate them, and neither needs a list of
which files are hand-written, because such a list goes stale too:

- **the headline pair** — a count of organisations *and* one of public code
  repositories within 160 characters, which a lone integer is not. The window
  spans a line wrap, since the generated index wraps that sentence;
- **an unqualified noun** — the number must sit immediately before it, so
  "195 **gem** organisations" is not a claim about the total.

### `.yaml` is in the walk

It was not, and both checks were blind to it. `.md`, `.html` and `.toml` were
read; the file that is **neither generated nor read** is a configuration file,
and that is where both defects of 2026-11-10 lived. Adding the extension
surfaced a second one on its first run:

```
catalog: 1 dead link(s) in the hand-written pages:
  ../gd-docs/hugo.yaml: go-desktop/edit — no such repository
```

That was the docs site's `editURL` base, so every *"Edit this page on GitHub"*
link was a 404 — against a repository named `edit` that does not exist, at a
path with the language doubled (`content/en/en/…`). Fixed in `go-desktop/docs`;
the same mistake is in 75 of the 97 Hextra docs sites on this machine's canonical
clone farm that render an edit link, 64 of them missing the repository segment.
That is filed for the fleet as go-fleettools/fleettools#287, and
`editurl --all` prints the correct base for each, rather than being swept from
here. (An earlier version of this paragraph said 77 of 100 and 66: those counted
sites that render no edit link at all.)

Adding a family needs nothing outside this repository: the documentation site
is Hugo with Hextra, whose sidebar is built from the pages under
`content/en/families/`, so the page `generate` writes is reachable as soon as it
exists. (The MkDocs site this replaced needed a `mkdocs.yml` nav line per family.)

## Standards

Pure Go, `CGO_ENABLED=0`, **zero dependencies**: the two API endpoints needed here
are a fraction of what a client library would bring. **100% statement coverage** as
a CI gate, error branches included — which is why the JSON encoder is behind an
unexported helper, and why a family renders itself instead of being looked up by a
key that cannot be missing. Validated on all six of Go's 64-bit targets.
BSD-3-Clause.
