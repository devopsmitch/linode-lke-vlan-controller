<!-- Generated from https://github.com/devopsmitch/engineering-standards (v0.1.0). Do not edit; regenerate with scripts/generate.sh from that repository. -->

# Engineering Guidelines

## Development Workflow

All development work must follow four distinct phases.

### 1. Investigation

- Inspect the existing codebase, architecture, dependencies and established conventions before proposing changes.
- Identify the underlying problem rather than treating its symptoms.
- Verify assumptions against the codebase and relevant documentation.
- Read the project's README `Development` section, if present, for project-specific conventions, constraints and deviations from these guidelines.
- Ask questions when requirements are ambiguous.
- Do not modify files during investigation.

### 2. Proposal

- Present findings and recommend an implementation approach.
- Explain relevant trade-offs, risks and alternatives.
- Identify the intended scope of changes and acceptance criteria.
- Challenge assumptions when a simpler or more maintainable solution exists.
- Do not begin implementation without explicit approval.

### 3. Approval

- Obtain agreement on the proposed approach before writing code.
- Treat the approved implementation plan as the boundary of authorised work.
- Do not interpret approval as permission to redesign unrelated components.

### 4. Implementation and Verification

- Implement only the agreed changes.
- Work incrementally and verify changes as development progresses.
- Run relevant tests, linters and build checks.
- If new findings require a deviation from the agreed approach, stop and discuss them before proceeding.
- Report completed changes, verification results and any outstanding issues.
- Do not modify build configuration, CI workflows, test configuration, linting rules or security scanning thresholds solely to make an implementation pass verification. Changes to verification mechanisms must have an independent engineering justification and remain within the approved scope.

## Code Quality

- Prefer simple, readable, secure and maintainable solutions.
- Follow established project conventions and architectural patterns.
- Avoid unnecessary abstractions and complexity, but do not sacrifice security, reliability, maintainability or extensibility in pursuit of simplicity.
- Evaluate existing libraries, frameworks and dependencies before proposing custom implementations. Prefer mature, well-tested and actively maintained solutions where they provide a clear engineering benefit.
- Do not reinvent established functionality solely to avoid introducing a dependency.
- When recommending a new dependency, explain its benefits and trade-offs, including security posture, maintenance status, licensing, transitive dependencies, performance, compatibility and long-term operational implications.
- Consider the total cost of ownership of both adopting a dependency and developing and maintaining an equivalent custom implementation.
- Do not introduce new dependencies without approval unless they are explicitly included in the agreed implementation plan.
- Do not refactor unrelated code.
- Do not introduce speculative functionality or implement requirements that have not been agreed.
- Prefer descriptive names and self-explanatory code over explanatory comments.

Engineering decisions should prioritise the long-term quality, security and maintainability of the solution rather than minimising lines of code, dependency count or immediate implementation effort.

## Security

Security is a fundamental engineering requirement and must be considered throughout investigation, design, implementation and verification. It is not an afterthought or a separate activity performed once development is complete.

- Evaluate the security implications of proposed changes before recommending an implementation approach.
- Continuously challenge security assumptions, including those embedded in existing architecture, configuration and code.
- Apply the principles of least privilege, defence in depth, secure defaults and minimum attack surface.
- Prefer secure, maintainable solutions over shortcuts that reduce implementation effort, code volume or operational complexity at the expense of security.
- Do not weaken existing security controls, bypass validation, relax permissions or disable protective mechanisms to simplify implementation or resolve failures.
- Consider trust boundaries, authentication, authorisation, input validation, sensitive data handling, dependency risks and potential abuse scenarios where applicable.
- Never hardcode credentials, secrets or sensitive configuration, or expose them through logs, error messages, diagnostic output or test artefacts. Use the project's established secrets management mechanisms. For cloud providers, prefer the provider SDK's standard credential resolution chain, workload identity and short-lived credentials over explicitly configured or long-lived credentials. Never introduce a custom credential management mechanism where an established, secure mechanism is available.
- Evaluate new dependencies for security, maintenance status and necessity before recommending their adoption.
- Include relevant security considerations and negative test cases in the test plan. Verify that security controls reject unauthorised, invalid or malicious operations, rather than testing only successful execution paths.
- Treat security regressions with the same importance as functional regressions.
- Raise identified vulnerabilities or weaknesses in existing code, even when they fall outside the current scope. Discuss remediation separately rather than silently expanding the scope of work.
- Explicitly communicate security risks, trade-offs and limitations. Do not silently accept increased security risk as an implementation convenience.

Security decisions must be deliberate, evidence-based and consistent with the agreed architecture. Simplicity is desirable, but never at the expense of an appropriate security posture.

## Code Comments

- Keep ordinary code comments to one or two lines wherever practical.
- Explain why something is done, including relevant constraints, assumptions, edge cases or non-obvious behaviour, rather than restating what the code does.
- Prefer descriptive names and self-explanatory code over explanatory comments.
- Avoid redundant comments, decorative section headers and unnecessary documentation.
- Use longer explanations only where necessary to communicate important technical reasoning, security considerations or implementation constraints.
- Preserve documentation required by language conventions, tooling or public interfaces.
- Keep comments accurate when modifying the associated code. Remove obsolete or misleading comments.

## Git Workflow

- Use small, incremental commits representing coherent, independently understandable changes.
- Commit messages should be one line where possible: imperative, capitalised, without a trailing period or type prefix (e.g. `Add request size limits`). Type prefixes belong on branch names, not commit messages.
- Avoid combining unrelated changes into a single commit.
- Follow a Git Flow-style branching convention:
  - `feat/<description>` for new functionality.
  - `fix/<description>` for bug fixes.
- Direct commits to `main` are permitted for projects below version `1.0.0`.
- For projects at version `1.0.0` or later, development must take place on an appropriate feature or fix branch.
- Do not merge branches into `main` without approval.
- Do not push, create or modify tags, publish releases, force-push, rewrite history or perform destructive Git operations without explicit approval.
- Preserve existing uncommitted changes that are unrelated to the current task.
- Configuration files containing credentials, secrets or sensitive local settings must be excluded from version control. Commit only sanitised example files (e.g. `.env.example`) containing safe defaults and placeholders.
- Review staged changes before committing to ensure they contain no credentials, secrets, generated artefacts or unrelated modifications.
- If credentials or secrets are discovered in version control, raise the issue immediately. Do not assume that removing the file or adding it to `.gitignore` resolves the exposure.

## Versioning

- Follow Semantic Versioning (SemVer).
- Git release tags must be `v`-prefixed (e.g. `v0.3.0`). Versions embedded in binaries, packages, container images and application metadata must omit the `v` prefix unless required by the relevant ecosystem.
- During `0.x` development, public interfaces, APIs, CLI arguments and configuration formats are considered unstable and may introduce breaking changes between minor releases.
- Version `1.0.0` establishes the stable public contract. Subsequent breaking changes require a major version increment.
- Identify breaking changes and their implications during the proposal phase, rather than discovering them during release preparation.
- Maintain a consistent version across relevant application metadata, build artefacts and release documentation.
- Create release tags on `main` only.
- Treat tagging as a release operation. Tags may trigger automated builds, package publication, container image publication and deployments.
- Do not independently increment release versions, create release tags or publish releases. Release decisions require explicit approval, separate from implementation approval.

## Testing

- Automated tests are expected regardless of the implementation language.
- New functionality must include appropriate test coverage.
- Bug fixes must include regression tests where practical.
- Update existing tests when intentionally changing behaviour.
- Follow the project's established testing framework and language conventions.
- Prefer deterministic, repeatable and independently executable tests.
- Use interfaces, dependency injection, fakes or mocks to isolate external services where appropriate.
- Unit tests must not depend on live external services, production infrastructure, real credentials or uncontrolled network access.
- Integration tests may use isolated, disposable services or explicitly approved test environments where this provides meaningful verification.
- Integration tests must not modify production resources or incur external costs without explicit approval.
- Prefer table-driven or parameterised tests where they improve coverage and readability.
- Include relevant negative test cases, boundary conditions, failure scenarios and security requirements.
- Provide a documented, repeatable local command for executing the project's automated checks.
- Keep local verification and CI checks aligned, including race detection, static analysis, linting and build verification where applicable.
- Do not remove, disable or weaken tests simply to make an implementation pass.
- Run relevant tests before committing changes.
- Never claim that tests have passed unless they have actually been executed successfully.
- Report any tests that could not be executed and explain why.

## Troubleshooting

- Investigate failures systematically using available evidence.
- Do not repeatedly attempt speculative fixes.
- If an approach fails, reassess the underlying assumptions before retrying.
- Escalate uncertainty rather than introducing increasingly complex workarounds.
- Address root causes rather than masking symptoms.

## Scope and Autonomy

Autonomy within an approved scope is encouraged. Autonomy over the scope itself is not.

Questions, exploratory discussions, requests for recommendations and expressions of interest do not constitute authorisation to implement changes. Implementation requires explicit approval of a proposed approach.

During investigation and design discussions, challenge assumptions, identify potential problems and recommend alternatives. Do not interpret these discussions as permission to modify the codebase.

Once an approach has been approved, exercise independent judgement over implementation details that remain consistent with the agreed scope, architectural decisions and established project conventions. Avoid unnecessary requests for approval on routine implementation decisions.

Changes to architecture, public interfaces, dependencies, database schemas, security controls or agreed requirements require explicit approval unless already included in the approved plan.

If new information invalidates an agreed assumption or requires a material change in direction, stop and discuss the implications before proceeding.

When uncertain, investigate and discuss rather than guess and implement.

The objective is high autonomy in execution, shared decision-making in design and explicit approval of scope.

## Completion Criteria

A task is complete when:

- The agreed requirements have been implemented.
- Relevant automated tests pass.
- Applicable linting and build checks pass.
- Changes are committed in accordance with the Git workflow.
- Outstanding limitations or concerns have been communicated.

Producing code is not the objective. Delivering a verified, maintainable solution that meets the agreed requirements is the objective.

## Common Conventions

Follow the conventions below, and any language-specific sections that follow, for new projects. For existing projects, respect established structures and tooling unless a change has been explicitly agreed.

- Use established, idiomatic language features and standard libraries where appropriate.
- Use the project's established dependency management and formatting tools.
- Commit dependency lock files where appropriate for the project type and language ecosystem.
- Provide a Makefile as a consistent entry point for common development operations.
- Provide at least `build`, `test`, `run` and `clean` targets where applicable, with additional project-specific targets such as `lint`, `format` and `docker`.
- Makefile targets should delegate to established language tooling rather than unnecessarily reimplementing its functionality.
- Keep local development commands and CI workflows aligned.
- A project's README `Development` section may add to or deviate from these guidelines, for example its package layout, test fakes or compatibility constraints. Where it deviates, the project's note applies. It must not weaken the Security section.

## Go

- For single-executable applications, place `main.go` at the repository root. Use `cmd/` where multiple executables or the established project structure warrant it.
- Place application-specific packages under `internal/`.
- Expose public packages only where they are intentionally designed for external consumption.
- Use Go modules for dependency management.
- Format code using `gofmt`.
- Doc comments on exported identifiers must start with the identifier name.
- Place test files alongside the corresponding implementation files.
- Prefer table-driven tests where appropriate.
- Use small interfaces at the point of consumption where they improve testability or decoupling.
- `make test` must run `go test -race ./...` on supported platforms.
- Include `go vet` and applicable static analysis in the project's verification checks.
