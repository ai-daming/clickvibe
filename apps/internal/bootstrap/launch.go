// Service lifecycle and console handoff contracts for the post-ready
// sequence (Issue #1028). This file is the launch composition's only home:
// the downstream launch work fills EntryPostReadyHooks' LaunchHooks and owns
// starting or recognizing the selected services, the single-writer check and
// the console handoff with its session-limit reporting. The shared sequence
// that calls these hooks lives in postready.go and is not modified by launch
// implementations.
package bootstrap

// This file intentionally holds no implementation. The stage types
// (LaunchStage, LaunchRequest, LaunchHook, LaunchHooks) and the canonical
// order (OrderedLaunchStages) are declared in postready.go so both phases
// share one sequencing engine; they are documented there and referenced here
// to fix ownership: any change to launch semantics happens in the launch
// hooks, never by editing the shared sequence.
