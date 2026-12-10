## What this change does

<!-- One or two sentences. What does the project gain? -->

## Why

<!-- The problem or need behind the change. Link the issue it closes, if any. -->

## How it was tested

- [ ] `go test -race ./...` passes in `engine/`
- [ ] `go vet ./...` is clean
- [ ] New or changed behaviour is covered by tests
- [ ] Node, Python, Go SDK, or Rust Doctor tests pass, where the change touches them

## Format and safety

- [ ] This change does not alter the .rizz file format, the Brainrot wire encoding, or the encryption envelope
- [ ] If it does alter any of those, the conformance vectors pass and the change is called out in bold at the top of this description
- [ ] No user file can be damaged by this change, or the risk is explained above

## Notes for the reviewer

<!-- Anything that needs a careful look, or context that is not in the code. -->
