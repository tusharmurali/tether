# Working on tether

tether is a chat bridge for coding agents: small, fast, and built only from approaches that are documented and intended. Speed comes from the design, not from tricks.

## The test for every choice

Choose what most people would build: the popular, documented, idiomatic way, the one that would occur to someone first and that you would arrive at again if you started over with nothing. This holds for code, design, behaviour and defaults alike.

- Use each API the way its documentation intends. Fill each field with what it is for.
- Nothing bespoke, hand-rolled or ad hoc: no lookup tables, heuristics, special cases or workarounds. If a piece of logic needs patching after a bad result, the approach is wrong; remove it.
- What exists has no standing. Judge a feature, a default or a past decision as if it were proposed today, and cut what fails.
- Every behaviour a reply can have is a setting with a sensible default. A documented approach that is not the default can be offered as an option.
- A feature belongs here only if a bridge is the natural place for it. What belongs to the agent or to a bot's own configuration stays there.

## When the rules pull apart

1. What the protocol gives beats logic of our own, even when our own would look better.
2. When precedent is the question, large projects outweigh small ones.
3. No single project is the standard. With the precedent known, decide as you would with a fresh mind.

## Before proposing a commit

- Name anything in the diff that no API documentation or large project does. Remove it or say why it stays.
- Prove the change with a real run and read the result back. Say "unverified" for anything that is not.
- `gofmt -l .`, `go vet ./...`, `staticcheck ./...` and `go test -race ./...` are clean.
- New behaviour has a test that fails without it.
- The README describes what the change does. Comments say what the code is for, not how it changed.

## Keep out of the repository

Secrets, internal hostnames, IDs and tool names, and code copied from other bridges.
