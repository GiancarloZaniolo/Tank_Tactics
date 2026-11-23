# Tank Tactics development instructions

- [x] Verify that the copilot-instructions.md file in the .github directory is created.

- [x] Clarify Project Requirements — Go server, browser frontend, modular local-file encryption; rules in ../RULES.md.

- [x] Scaffold the Project — Go module and embedded browser assets in the existing impl directory.

- [x] Customize the Project — Rules engine, filtered API, recovery sessions, encrypted snapshots, and browser controls implemented.

- [x] Install Required Extensions — No extensions required by this project setup.

- [x] Compile the Project — go build, go vet, go test -race, and JavaScript syntax checks passed.

- [x] Create and Run Task — Test task passed; workspace build, test, and run tasks configured.

- [x] Launch the Project — Normal launch confirmed; browser creation, joining, start, movement, cancellation, and session logout checked.

- [x] Ensure Documentation is Complete — README covers launch, rules, API, security boundaries, and Key Vault migration; template comments removed.

## Conventions

- Work from this project directory. Preserve the parent rules and transcript.
- Follow ../RULES.md: Manhattan distance, 2 AP upgrades, fixed day boundaries, and juror-only ballot visibility. Do not change game rules implicitly.
- Use Go standard-library implementations and embedded vanilla browser assets unless a dependency is justified.
- Run `go test -race ./...`, `go vet ./...`, `go build .`, and `node --check web/app.js` after changes.
- Public and private views must be explicit projections. Never serialize full Match or Tank objects to client responses.
- Do not log secret state, cookies, recovery tokens, private transfers, or nonlethal attacker identities.
- Persist encrypted candidate state before publishing it. Preserve request receipts and fail closed on persistence errors.
- Keep encryption providers behind securestore.KeyWrapper. Key Vault integration belongs at startup, not in game logic.
- Require TLS and secure cookies for remote deployment. At-rest encryption does not protect against the process operator.
- Keep data and keys out of source control; never silently replace a lost key for existing state.
