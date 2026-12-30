// First-repository import contracts for the post-ready sequence
// (Issue #1028). This file is the import composition's only home: the
// downstream import work fills EntryPostReadyHooks' ImportHooks here-adjacent
// implementation and owns repository selection, preview derivation
// (reusing the environment-check suggestions), validation and the idempotent
// registration into server.json. The shared sequence that calls these hooks
// lives in postready.go and is not modified by import implementations.
package bootstrap

// This file intentionally holds no implementation. The stage types
// (ImportStage, ImportRequest, ImportHook, ImportHooks) and the canonical
// order (OrderedImportStages) are declared in postready.go so both phases
// share one sequencing engine; they are documented there and referenced here
// to fix ownership: any change to import semantics happens in the import
// hooks, never by editing the shared sequence.
