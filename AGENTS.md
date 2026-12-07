# Agent instructions

## Before you push

Run `make lint` and fix everything it reports before committing Go changes.
CI runs the same target, so code that fails it locally fails the `lint` check.
`make lint.fix` fixes formatting and import order automatically.
