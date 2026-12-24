# AGENTS.md — k8s

CANONICAL fleet authority — the greenfield replacement for the legacy
infra render/apply stack. `quadra.yaml` is the single hand-maintained
intent file; `values/apps/*` + `flux/` are GENERATED + gate-checked;
Flux reconciles committed state.

## Operate model (fleet law)

- **There is no deploy key.** You push the code; CI/CD builds via the
  Forgejo runner; GitOps deploys via Flux — `git push` is the deploy
  trigger. Nothing deploys from this box.
- All work happens via the release train, never on the dev box.