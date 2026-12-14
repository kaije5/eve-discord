#!/usr/bin/env bash
# Verifies the documentation tree required by docs/product/master-prompt.md §19 and §20.
# Exits non-zero on any missing file, missing title, or ADR missing a required heading.
set -u
cd "$(dirname "$0")/.."

fail=0
err() { echo "docs check: $*" >&2; fail=1; }

required=(
  docs/README.md
  docs/product/vision.md docs/product/requirements.md docs/product/mvp-scope.md
  docs/product/user-stories.md docs/product/acceptance-criteria.md
  docs/architecture/overview.md docs/architecture/domain-model.md
  docs/architecture/component-model.md docs/architecture/dependency-graph.md
  docs/architecture/event-model.md docs/architecture/worker-architecture.md
  docs/architecture/scheduling.md docs/architecture/database.md docs/architecture/redis.md
  docs/architecture/market-data.md docs/architecture/alert-engine.md
  docs/architecture/notification-delivery.md
  docs/integrations/discord.md docs/integrations/eve-esi.md docs/integrations/eve-sso.md
  docs/research/discord-platform.md docs/research/eve-esi.md docs/research/eve-sso.md
  docs/research/rust-dependencies.md docs/research/technical-validation.md
  docs/security/threat-model.md docs/security/authentication.md
  docs/security/secrets-management.md docs/security/data-retention.md
  docs/operations/deployment.md docs/operations/configuration.md docs/operations/observability.md
  docs/operations/backup-restore.md docs/operations/troubleshooting.md
  docs/operations/disaster-recovery.md
  docs/development/getting-started.md docs/development/testing.md
  docs/development/coding-standards.md docs/development/adding-commands.md
  docs/development/adding-workers.md docs/development/adding-modules.md
  docs/project-status.md
)
for f in "${required[@]}"; do
  [ -f "$f" ] || err "missing $f"
done

# every markdown file under docs/ starts with a level-1 title
while IFS= read -r f; do
  first=$(grep -m1 -v '^[[:space:]]*$' "$f" || true)
  case "$first" in
    "# "*) ;;
    *) err "$f has no level-1 title on its first non-empty line" ;;
  esac
done < <(find docs -type f -name '*.md')

# ADR headings
adr_headings=("## Status" "## Context" "## Decision" "## Alternatives" "## Trade-offs" "## Consequences" "## Reconsider when")
for f in docs/adr/[0-9][0-9][0-9][0-9]-*.md; do
  [ -f "$f" ] || continue
  for h in "${adr_headings[@]}"; do
    grep -qxF "$h" "$f" || err "$f lacks heading '$h'"
  done
done

# AGENTS.md headings (§20), checked once the file exists
if [ -f AGENTS.md ] || [ "${REQUIRE_AGENTS:-0}" = 1 ]; then
  agents_headings=("## Project purpose" "## Architectural boundaries" "## Repository structure"
    "## Approved technology stack" "## Development commands" "## Testing requirements"
    "## Documentation requirements" "## Security constraints" "## Dependency management"
    "## Database migrations" "## Worker requirements" "## Error handling" "## Code review"
    "## Definition of done")
  [ -f AGENTS.md ] || err "missing AGENTS.md"
  for h in "${agents_headings[@]}"; do
    grep -qxF "$h" AGENTS.md 2>/dev/null || err "AGENTS.md lacks heading '$h'"
  done
fi

if [ "$fail" -eq 0 ]; then echo "docs ok"; fi
exit "$fail"
