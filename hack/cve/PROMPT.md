# CVE ticket to patch release, agent prompt

Paste with the ticket id. Scripts: `hack/cve/` on `AndrewSirenko/karpenter-provider-aws@cve-automation`; core clone next to it (`CORE=`).

```
CVE ticket <TICKET>. Use hack/cve/*.sh. Never push to upstream; fork branches and fork tags only.
1. Read the ticket (TicketingReadActions get-ticket). Collect every CVE-/GHSA-/GO- id.
2. hack/cve/plan.sh <ids>. Group rows by repo+line.
3. action=bump: hack/cve/bump.sh <repo> <line> <ids,comma> <module@fixed>... (stdlib@<go>).
   Fix in core/provider code on main: add --pick <main sha>.
   exit 4: resolve conflicts keeping the line's own APIs, `git cherry-pick --continue`, rerun with RESUME=1.
   exit 2 (k8s/controller-runtime minor change) or 3 (vulns not reduced): stop and report.
4. hack/cve/prove.sh <core worktree> <line> [<provider worktree>]. Needs PASS.
5. action=release, or after a human merges step 3: hack/cve/release.sh <repo> <line> <ref>.
6. Auto image ticket: draft an EKSKarpenterController CR pinning the module (karpenter-auto-bump); don't publish.
7. Reply with: plan table, compare links, govulncheck before/after, proof.md, tag links. Draft the ticket
   comment; don't post it.
```

Exit codes: 2 refused (minor change), 3 refused (govulncheck not better), 4 cherry-pick conflict.
Outputs land in `$OUT` (default `../cve-out`): `<repo>-<line>-pr.md`, `<line>-proof.md`, `<repo>-<tag>-notes.md`.
