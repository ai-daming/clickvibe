package intake

// Native session salvage and Server handoff for spooled Intake call
// evidence (#641). A handoff uploads every native-session original before
// the call record that references it, skips already-confirmed attachments
// on replay, and removes the local spool only after the Server confirms the
// record. Restart draining uses the persisted archive token and never runs a
// model or creates an Issue.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/intakeapi"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/tempwrite"
	"github.com/ai-daming/clickvibe/apps/internal/usage"
)

// salvageCLIState moves any allowlisted native session bytes still present in
// a private CLI state directory inside the call spool into the durable call
// files before that state directory is removed. A crash during a model call
// leaves the same directory for recovery here; the model is never re-run.
func salvageCLIState(dir string, env *spoolEnvelope) (bool, error) {
	if env.Record.Call == nil {
		return false, nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, err
	}
	var states []string
	for _, e := range entries {
		if e.IsDir() && strings.HasPrefix(e.Name(), "cli-") {
			states = append(states, filepath.Join(dir, e.Name()))
		}
	}
	if len(states) == 0 {
		return false, nil
	}
	changed := false
	failed := false
	cli := env.Record.Call.CLI
	call := env.Record.Call
	var allGaps []string
	var removable []string
	for _, state := range states {
		if cli == "" {
			allGaps = append(allGaps, "native session capture unsupported for CLI")
			failed = true
			continue
		}
		files, gaps, err := scanNativeFiles(cli, state)
		if err != nil {
			// Real I/O errors while inspecting the state directory are not
			// honest gaps: keep the directory and retry later.
			return false, err
		}
		archived, copyGaps := copyNativeFiles(dir, cli, files)
		allGaps = append(allGaps, gaps...)
		if len(copyGaps) > 0 {
			// Fail-closed: keep the private CLI state directory for a later
			// retry instead of appending a misleading permanent Missing or
			// persisting an interrupted record with fabricated raw-output gaps.
			return false, fmt.Errorf("native session copy incomplete: %s", joinNativeGaps(copyGaps))
		}
		if len(files) == 0 {
			allGaps = append(allGaps, "the CLI produced no native session files")
		}
		// Merge entries by Rel, replacing any same-path archive from a
		// previous interrupted copy with the exact bytes just copied.
		byRel := map[string]protocol.JournalEntry{}
		for _, en := range call.Native {
			byRel[en.Rel] = en
		}
		for _, a := range archived {
			byRel[a.Entry.Rel] = a.Entry
		}
		call.Native = call.Native[:0]
		for _, en := range byRel {
			call.Native = append(call.Native, en)
		}
		sort.Slice(call.Native, func(i, j int) bool { return call.Native[i].Rel < call.Native[j].Rel })
		// Recompute usage/session/model from all archived native files
		// that are present locally; unknown stays zero.
		localFiles := make([]archivedNative, 0, len(call.Native))
		for _, en := range call.Native {
			local := filepath.Join(dir, "files", filepath.FromSlash(en.Rel))
			if _, err := os.Stat(local); err == nil {
				localFiles = append(localFiles, archivedNative{Entry: en, LocalPath: local, OriginalRel: strings.TrimPrefix(en.Rel, "native/")})
			}
		}
		session, model, agg := extractNativeFacts(cli, localFiles)
		if session != "" {
			call.NativeSession = session
		}
		if model != "" {
			call.Model = model
		}
		call.Usage = agg
		// Per-request usage facts (#645). When every archived native entry
		// has local bytes the parse is complete, so facts are recomputed
		// wholesale — replay and full rescan of the same originals yield
		// the same stable keys and never duplicate. When some originals
		// are only on the Server (compressed away locally) merge what this
		// partial parse saw into the retained facts via usage.Merge.
		callFacts := extractNativeUsageFacts(cli, localFiles)
		if len(localFiles) == len(call.Native) {
			call.Facts = callFacts
		} else {
			call.Facts, _ = usage.Merge(call.Facts, callFacts)
		}
		// #1194: the salvaged call's observed request facts just changed —
		// recompute the credential selection's outcome and launch totals
		// from them (crash recovery covers the same facts as the live path).
		refreshCallCredentialSelection(call)
		removable = append(removable, state)
		changed = true
	}
	if len(allGaps) > 0 {
		if g := joinNativeGaps(allGaps); g != "" {
			appendMissingRecord(&env.Record, g)
			changed = true
		}
	}
	if changed {
		if err := persistSpoolEnvelope(dir, *env); err != nil {
			return false, err
		}
	}
	// Only now, after the bytes are durably in the call spool and the
	// record is persisted, may the private CLI state directory be removed.
	for _, state := range removable {
		if err := os.RemoveAll(state); err != nil {
			return false, fmt.Errorf("cli state cleanup: %w", err)
		}
	}
	if failed {
		return false, errors.New("native session capture incomplete")
	}
	return changed, nil
}

func archiveSpoolEntry(ctx context.Context, sink archiveWriter, dir string) error {
	// Every handoff path converges here, so this entry is the single
	// place that claims the same non-blocking occupancy lock the round
	// begin holds. A competitor keeps its directory completely untouched:
	// no recovery, salvage, send or removal. The lock is held from here
	// until the Server confirms the record or the attempt fails.
	occ, err := occupySpool(dir)
	if err != nil {
		if errors.Is(err, tempwrite.ErrOccupied) {
			return err
		}
		return fmt.Errorf("spool occupancy: %w", err)
	}
	defer func() {
		if occ != nil {
			_ = occ.Close()
		}
	}()
	if err := recoverPendingSpool(dir); err != nil {
		return fmt.Errorf("pending spool recovery failed: %w", err)
	}
	env, err := readSpoolEnvelope(dir)
	if err != nil {
		return err
	}
	if env.Record.Call == nil {
		return errors.New("spool record without call payload")
	}
	call := env.Record.Call
	changed := false
	if call.Outcome == "running" {
		call.Outcome = "interrupted"
		call.Cause = "model process interrupted before capture completed"
		if call.Output == "" {
			appendMissingRecord(&env.Record, "raw output not captured before process interruption")
		}
		changed = true
	}
	if salvaged, err := salvageCLIState(dir, &env); err != nil {
		return fmt.Errorf("native session salvage failed: %w", err)
	} else if salvaged {
		changed = true
	}
	// #1194: the interrupted/crash-recovered record's final outcome is now
	// known — recompute the credential selection's outcome and totals from
	// it and the record's observed facts.
	if env.Record.Call != nil && env.Record.Call.CredentialSelection != nil {
		// A re-refresh is idempotent, so persisting the rewritten record is
		// always safe; the flag keeps the first rewritten version durable.
		changed = true
		refreshCallCredentialSelection(env.Record.Call)
	}
	if changed {
		if err := persistSpoolEnvelope(dir, env); err != nil {
			return err
		}
	}
	// Upload native originals before the call record that references them,
	// so every digest in Call.Native belongs to an attachment record of the
	// same conversation. Replays skip already-confirmed attachments.
	ledger := readHandoff(dir)
	kept := make([]protocol.JournalEntry, 0, len(call.Native))
	recordChanged := false
	for _, entry := range call.Native {
		if up, ok := ledger.Uploaded[entry.Rel]; ok && up.Digest == entry.Digest && up.Size == entry.Size {
			kept = append(kept, entry)
			continue
		}
		local := filepath.Join(dir, "files", filepath.FromSlash(entry.Rel))
		f, err := openVerifiedSpoolFile(local, entry)
		if err != nil {
			if errors.Is(err, errSpoolOriginalMissing) {
				// A local original disappeared or was damaged beyond recovery
				// before handoff: do not fabricate a digest reference without
				// bytes. Mark the gap honestly and keep every surviving fact.
				appendMissingRecord(&env.Record, "native session original missing before archive: "+strings.TrimPrefix(entry.Rel, "native/"))
				recordChanged = true
				continue
			}
			// Any other failure (sharing violation, permission, read, stat,
			// seek) is transient or diagnosable: keep the spool so a later
			// retry can succeed once the holder releases the file.
			return err
		}
		origRel := strings.TrimPrefix(entry.Rel, "native/")
		key := fmt.Sprintf("call:%s:native:%s", env.Record.Key, strings.ReplaceAll(origRel, "/", ":"))
		receipt, aerr := sink.ArchiveAttachment(ctx, key, protocol.IntakeAttachmentMeta{
			Name: origRel, ContentType: contentTypeForNative(origRel),
		}, io.NopCloser(f))
		closeErr := f.Close()
		if aerr == nil {
			aerr = closeErr
		}
		if aerr != nil {
			return aerr
		}
		if receipt.Digest != entry.Digest || receipt.Size != entry.Size {
			return errors.New("archived native session receipt mismatch")
		}
		if err := markHandoffUploaded(dir, entry.Rel, entry.Digest, entry.Size); err != nil {
			return err
		}
		kept = append(kept, entry)
	}
	if recordChanged || len(kept) != len(call.Native) {
		call.Native = kept
		if err := persistSpoolEnvelope(dir, env); err != nil {
			return err
		}
	}
	if err := sink.Archive(ctx, env.Record); err != nil {
		// #1194: an old (or rolled-back) Server strict-decodes the intake
		// archive and answers a definite pre-write 400 when the record
		// carries credential_selection. The call archive must still publish:
		// strip the selection on the wire copy, mark the absence explicitly
		// in the archived record, downgrade the negotiated capability so
		// later calls omit the selection at source, and retry once. Any
		// other failure — transient outage, 409 key conflict, a 400 that
		// survives the strip — keeps the original error and the spool.
		if env2, ok := stripSelectionForUnsupportedPeer(env, err); ok {
			if err2 := sink.Archive(ctx, env2.Record); err2 != nil {
				return err2
			}
			env = env2
			downgradeSelectionPeer()
			noteSelectionDeferred()
		} else {
			return err
		}
	}
	// The Server confirmed the complete record. Windows cannot remove a
	// directory that holds an open lock file, so the confirmed primary
	// record and the interrupted-persistence sidecar are removed while the
	// lock is held; then the occupancy itself is released and the whole
	// directory is removed.
	if err := os.Remove(filepath.Join(dir, "record.json")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	_ = os.Remove(filepath.Join(dir, "handoff.json"))
	_ = removePendingEnvelope(filepath.Dir(filepath.Dir(dir)), dir)
	occ.Close()
	occ = nil
	return os.RemoveAll(dir)
}

// stripSelectionForUnsupportedPeer reports whether a failed archive write
// is the old Server's definite pre-write strict-decode rejection (HTTP 400
// on the archive operation) of a record carrying the credential selection,
// and returns the wire copy without it plus the explicit missing marker.
// Nothing is persisted: the spool keeps its evidence until the write truly
// succeeds, and any other failure keeps its original error.
func stripSelectionForUnsupportedPeer(env spoolEnvelope, err error) (spoolEnvelope, bool) {
	var f *intakeapi.Failure
	if !errors.As(err, &f) || f.Operation != "archive" || f.Reason != "upstream HTTP 400" {
		return env, false
	}
	if env.Record.Call == nil || env.Record.Call.CredentialSelection == nil {
		return env, false
	}
	out := env
	call := *env.Record.Call
	call.CredentialSelection = nil
	out.Record.Call = &call
	appendMissingRecord(&out.Record, "credential selection not archived: the server does not accept the selection archive")
	return out, true
}

// drainArchive lists pending call spools and hands them off using their
// persisted archive credentials. It never launches a model or creates an
// Issue; already archived facts are idempotent no-ops on the Server.
func drainArchive(ctx context.Context, cfg Config, token string, only func(protocol.IntakeScope) bool) int {
	spool := newCallSpool(cfg)
	entries, err := os.ReadDir(spool.entriesDir())
	if err != nil {
		return 0
	}
	done := 0
	for _, ent := range entries {
		if !ent.IsDir() {
			continue
		}
		dir := filepath.Join(spool.entriesDir(), ent.Name())
		env, err := readSpoolEnvelope(dir)
		if err != nil {
			slog.Warn("intake call archive pending", "reason", "malformed or incomplete spool record")
			continue
		}
		if only != nil && !only(env.Record.Scope) {
			continue
		}
		if env.ArchiveToken == "" {
			continue
		}
		sink := intakeapi.NewArchiveClient(cfg.Server, token, env.ArchiveToken)
		// archiveSpoolEntry claims the same non-blocking occupancy lock; a
		// competitor is skipped silently and never counted as done.
		if err := archiveSpoolEntry(ctx, sink, dir); err != nil {
			if errors.Is(err, tempwrite.ErrOccupied) {
				continue
			}
			slog.Warn("intake call archive pending", "reason", archiveReason(err))
			continue
		}
		done++
	}
	return done
}

// DrainPending resumes handing off local call evidence for every original
// conversation whose archive credential was persisted. It is safe to call on
// process startup and periodically; it never re-runs the model.
func DrainPending(ctx context.Context, cfg Config, token string) int {
	return drainArchive(ctx, cfg, token, nil)
}

// RunArchiveDrain retries pending handoffs on startup and then at a fixed
// interval until ctx ends. Each attempt has a bounded timeout.
func RunArchiveDrain(ctx context.Context, cfg Config, token string, every time.Duration) {
	if every <= 0 {
		every = 5 * time.Second
	}
	drain := func() {
		actx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		_ = DrainPending(actx, cfg, token)
	}
	drain()
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			drain()
		}
	}
}
