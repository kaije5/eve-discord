# Acceptance criteria

Authoritative source for the MVP acceptance criteria and their verification evidence. The criteria are the list in master prompt section 30 (`docs/product/master-prompt.md`); this file records each one's evidence as phases deliver. Nothing is marked verified without a test run or a live check recorded here.

Evidence classes: **Test** (automated, run), **Live** (checked against the real service), **Doc**, **Not yet**.

| Area | Criterion (short form) | Evidence |
|---|---|---|
| Engineering | Formatting, clippy, unit and integration tests pass | Test: Phase 1 (33 tests), CI definition not yet run on GitHub |
| Engineering | Docker image builds | Test: built with podman, Phase 1 |
| Engineering | Docker Compose starts with valid configuration | Not yet (Phase 7) |
| Engineering | Architecture documentation matches the implementation | Doc: reviewed at each phase |
| Security | Secrets never logged; config errors never echo values | Test: Phase 1 configuration tests |
| Security | Stored credentials encrypted; ownership enforced; input validated | Not yet (Phases 3 to 5) |
| Discord and authentication | All criteria | Not yet (Phase 3); DM delivery behavior Live (spike, Phase 0) |
| Market functionality | All criteria | Not yet (Phases 4 and 5) |
| Worker functionality | All criteria | Not yet (Phase 2) |
| Persistence | All criteria | Not yet (Phase 2) |

Section 30 also requires that live verification needing unavailable credentials is reported as incomplete, never as passed.
