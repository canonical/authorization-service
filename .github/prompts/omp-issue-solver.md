You are resolving GitHub issue #ISSUE_NUMBER in this repository (canonical/authorization-service, a Go 1.26 gRPC and REST authorization microservice).

1. Read the issue context saved at `issue-context.json` in the workspace root (number, title, body, and full discussion as JSON).
2. Explore the relevant code and implement a complete, minimal fix. Follow this repository's conventions: `AGENTS.md` at the repository root and the OpenSpec artifacts under `openspec/`.
3. Never commit or push to `main`/`master`: you are already on a dedicated work branch created for you by the workflow.
4. If you add or edit anything under `openspec/`, you MUST run `openspec validate --all --strict` and resolve every failure.
5. Run the repository verification suite before finishing: `openspec validate --all`, `make mocks`, `make build`, `go vet ./...`, `make lint`, and `make test`. Use `openspec validate --all --strict` after OpenSpec edits. Run `make test-int` for changes under `internal/repository/`, `internal/integration/`, `migrations/`, or `cmd/`. Do not finish successfully unless every required check passes.
6. Commit your changes with a Conventional Commit subject (for example `fix(authz): ...`, `feat(rules): ...`, `docs(openspec): ...`).
7. Do NOT push, open a pull request, or comment on GitHub: the workflow does that after you finish. End with a short summary of the root cause, the fix, and the tests you ran.
