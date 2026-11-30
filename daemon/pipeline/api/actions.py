"""Action dispatch and reply handling for the control API.

Each action maps to the existing recovery/reconciliation primitives in
``pipeline.core``; dispatch is a dict of methods so later issues (#190/#191)
can register additional actions without touching the HTTP layer.

Safety rules implemented here:
- resume never kills a live process (release_spec/release_job verify the live
  process marker; a hardcoded dead assumption is never used);
- resolve_unmerged requires an explicit remote PR state of OPEN or CLOSED via
  the strict ``GitHub.pr_state`` probe (an unrecognized status raises); the
  merge lock is released only then; ambiguous or remote failure stays
  reconcile (202), MERGED is a 409;
- cancel only frees a slot inside one transaction for pending (never-launched)
  work: a Spec may only be cancelled when it holds no claim in any state (a
  NULL pid may sit between claim and process launch), and a queued job only
  when neither a process nor a merge is active; anything else is 409 and the
  slot/state is kept. Cancelled tasks use the legacy ``closed`` state so
  IssueWatch does not restart them;
- retry_discovery never re-sends on an unknown remote outcome — the discovery
  row stays ``unknown`` and the request is answered 202 reconcile;
- approve_merge (#191) executes a recorded manual approval exactly once:
  exact reviewed PR/head/base/contract/round must match the durable candidate,
  the live GitHub PR and its required CI must be verifiably green (reads from
  the project's authenticated gh context, never from the request), FORCE is
  reset to 0 and the existing shell finish + merge guard run unchanged; any
  ambiguous outcome moves the job to the existing unmerged reconciliation
  path instead of retrying;
- reply is only accepted for a dsh task's current outstanding question with a
  typed question id and a revision CAS, persisted locally, no external send.
"""
from pipeline.api.serialize import global_id
from pipeline.runner import RunnerError


class ActionError(Exception):
    def __init__(self, status, code, message, reconcile=False):
        super().__init__(message)
        self.status = status
        self.code = code
        self.message = message
        self.reconcile = reconcile


class ControlActions:
    def __init__(self, store, node_id, is_alive, github=None, dsh=None, dsh_reconcile=None,
                 runner=None, guard=None):
        self.store = store
        self.node_id = node_id
        self.is_alive = is_alive
        self.github = github
        self.dsh = dsh
        self.dsh_reconcile = dsh_reconcile
        self.runner = runner
        self.guard = guard
        self._registry = {
            'resume': self.action_resume,
            'resolve_unmerged': self.action_resolve_unmerged,
            'approve_merge': self.action_approve_merge,
            'cancel': self.action_cancel,
            'retry_discovery': self.action_retry_discovery,
        }

    # -- dispatch ----------------------------------------------------------

    def run(self, task_id, action, body):
        handler = self._registry.get(action)
        if handler is None:
            raise ActionError(400, 'invalid_action', f"unknown action '{action}'")
        return handler(task_id, body or {})

    def register(self, action, handler):
        """Extension point for later issues; unknown names still 400 by default."""
        self._registry[action] = handler

    # -- reply -------------------------------------------------------------

    def reply(self, task_id, body):
        question_id = body.get('question_id')
        answer = body.get('answer')
        expected_revision = body.get('revision')
        if not isinstance(question_id, str) or not question_id.isdigit() \
                or not isinstance(answer, str) or not answer.strip():
            raise ActionError(400, 'bad_request',
                              'typed string question_id and non-empty answer are required')
        with self.store.connection() as db:
            db.execute('BEGIN IMMEDIATE')
            try:
                task = db.execute('SELECT * FROM tasks WHERE id=?', (task_id,)).fetchone()
                question = None
                if task and task['channel'] == 'dsh' and task['state'] == 'spec':
                    question = db.execute(
                        "SELECT * FROM dsh_spec_outcomes WHERE task_id=? AND kind='question' AND id=?",
                        (task_id, int(question_id))).fetchone()
                if not question or question['revision'] != task['revision']:
                    db.execute('ROLLBACK')
                    raise ActionError(409, 'invalid_state', f'unknown pending question {question_id}')
                if expected_revision is not None and int(expected_revision) != task['revision']:
                    db.execute('ROLLBACK')
                    raise ActionError(409, 'invalid_state', 'task revision changed; refetch and retry')
                message_id = f'control-reply:{question_id}'
                inserted = db.execute(
                    "INSERT OR IGNORE INTO messages(task_id,message_id,sender,text,state) VALUES(?,?,?,?, 'sent')",
                    (task_id, message_id, 'control-api', answer.strip())).rowcount
                if not inserted:
                    db.execute('ROLLBACK')
                    raise ActionError(409, 'invalid_state', 'answer already recorded')
                # Persisted locally only (no Feishu write); the revision bump
                # releases re-analysis (respec) eligibility.
                db.execute("UPDATE tasks SET revision=revision+1,state='spec',retry_after=0,retry_error=NULL "
                           "WHERE id=? AND revision=?", (task_id, question['revision']))
                db.execute('UPDATE messages SET revision=(SELECT revision FROM tasks WHERE id=?) '
                           'WHERE task_id=? AND message_id=?', (task_id, task_id, message_id))
                db.execute('COMMIT')
            except Exception:
                try:
                    db.execute('ROLLBACK')
                except Exception:
                    pass
                raise
        return 202, {'task': global_id(self.node_id, task_id), 'action': 'reply', 'accepted': True}

    # -- actions -----------------------------------------------------------

    def action_resume(self, task_id, body):
        # Exactly one reconcile candidate is resumed per request; resume only
        # unblocks it, it never touches a second candidate in the same call.
        claim = self._spec_claim(task_id)
        if claim:
            if claim['pid'] and claim['process_marker'] and self.is_alive(claim['pid'], claim['process_marker']):
                raise ActionError(409, 'invalid_state', 'Spec process is still running; nothing to resume')
            self.store.release_spec(task_id, self.is_alive)
            return 200, None
        job = self._reconcile_job(task_id)
        if job:
            if job['pid'] and job['process_marker'] and self.is_alive(job['pid'], job['process_marker']):
                raise ActionError(409, 'invalid_state', 'development process is still running; nothing to resume')
            self.store.release_job(job['id'], self.is_alive)
            return 200, None
        task = self.store.task(task_id)
        if task and task['state'] == 'blocked':
            import uuid
            outcome = self.store.resume_blocked_message(task_id, f'control-action:{uuid.uuid4()}', 'control-api')
            if outcome != 'resumed':
                raise ActionError(409, 'invalid_state', 'blocked task cannot currently be resumed; state guards refused')
            return 200, None
        raise ActionError(409, 'invalid_state', 'task is not awaiting reconciliation')

    def action_resolve_unmerged(self, task_id, body):
        job = self._reconcile_job(task_id)
        if not job or not job.get('merge_in_progress'):
            raise ActionError(409, 'invalid_state', 'job is not awaiting merge reconciliation')
        task = self.store.task(task_id)
        if not task or not task['pr']:
            raise ActionError(409, 'invalid_state', 'PR number is unavailable; inspect execution records first')
        repo = task['issue'].rsplit('#', 1)[0]
        try:
            state = self.github.pr_state(task['project'], repo, task['pr'])
        except Exception:
            # Remote outcome unknown: keep the merge lock, stay reconcile.
            return 202, {'task': global_id(self.node_id, task_id), 'action': 'resolve_unmerged',
                         'accepted': True, 'reconcile': True}
        if state == 'MERGED':
            raise ActionError(409, 'invalid_state',
                              'PR is merged; review the result and use the merged resume path instead')
        if state not in ('OPEN', 'CLOSED'):
            # Strictly unreachable via GitHub.pr_state; kept as a guard.
            return 202, {'task': global_id(self.node_id, task_id), 'action': 'resolve_unmerged',
                         'accepted': True, 'reconcile': True}
        self.store.release_job(job['id'], self.is_alive, confirmed_unmerged=True)
        return 200, None

    def _verify_green(self, task, repo, evidence):
        """Live required-CI gate bound to the exact refs: read refs, then the
        required checks, then refs again; the result counts only when the
        head/base is unchanged around the check read. Returns None when green;
        raises ActionError otherwise (unknown outcomes are never green)."""
        try:
            refs = self.github.pr_refs(task['project'], repo, evidence['pr'])
            checks = self.github.required_checks(task['project'], repo, evidence['pr'])
            refs_again = self.github.pr_refs(task['project'], repo, evidence['pr'])
        except Exception as exc:
            raise ActionError(409, 'invalid_state',
                              f'GitHub verification is unavailable ({exc}); not merging on unknown')
        if refs['state'] != 'OPEN' or refs['head'] != evidence['head'] or refs['base'] != evidence['base'] \
                or refs_again != refs:
            raise ActionError(409, 'invalid_state',
                              'reviewed PR/head/base no longer matches; rerun review')
        if checks and not all(item.get('bucket') == 'pass' for item in checks):
            raise ActionError(409, 'invalid_state',
                              'required checks are not green; refusing the merge')

    def action_approve_merge(self, task_id, body):
        """Manual-merge approval (#191). Exactly-once via the atomic
        candidate->merging promotion (which also moves the task to 'running' so
        the existing merge guards and finish transitions apply); required CI is
        verified live twice (before the claim and again after it, immediately
        before the shell merge). Every remote fact comes from the project's
        authenticated gh context, never from the request; the public task
        revision is an observation counter and is not compared here. FORCE is
        reset to 0 and the existing shell finish + merge guard run unchanged.
        A known gate denial (no external write) re-arms the candidate; an
        ambiguous outcome moves the job to the existing unmerged reconciliation
        path instead of retrying."""
        if not (self.runner and self.guard and self.github):
            raise ActionError(409, 'action_unavailable',
                              'approve_merge needs the execution runner, merge guard and GitHub context')
        task = self.store.task(task_id)
        if not task:
            raise ActionError(404, 'not_found', 'unknown task')
        candidate = self.store.manual_candidate(task_id)
        if not candidate or candidate['state'] not in ('candidate', 'ready_to_merge'):
            raise ActionError(409, 'invalid_state',
                              'no reviewed manual candidate is awaiting approval for this task')
        evidence = {'pr': candidate['pr'], 'head': candidate['head'], 'base': candidate['base'],
                    'round': candidate['round'], 'contract': candidate['contract_digest']}
        repo = task['issue'].rsplit('#', 1)[0]
        self._verify_green(task, repo, evidence)
        job = self.store.claim_manual_merge(task_id, evidence)
        if job is None:
            raise ActionError(409, 'invalid_state',
                              'approval no longer matches the task; refetch and retry')
        if self.store.merge_pending(job['id']):
            # A merge is already flagged in flight for this job: preserve
            # ambiguity instead of starting a second shell merge.
            self.store.settle_manual_merge(task_id, job['id'], 'ambiguous')
            return 202, {'task': global_id(self.node_id, task_id),
                         'action': 'approve_merge', 'accepted': True, 'reconcile': True}
        # Exact live re-check after the claim, immediately before the shell merge.
        try:
            self._verify_green(task, repo, evidence)
        except ActionError:
            self.store.settle_manual_merge(task_id, job['id'], 'refused')
            raise
        from pipeline.scope import execution_scope
        def _register(job_id, worker_arg, pid, marker, event_path, log_path):
            # The store keys the live-process registration on the exact claimed
            # worker; substitute it so the child is always owned/releasable.
            self.store.register_process(job_id, job['worker'], pid, marker, event_path, log_path)
        try:
            result = self.runner.finish(task['project'], task['issue'], self.store.path,
                                        job['id'], self.guard,
                                        lambda r, pr: self.github.is_merged(task['project'], r, pr),
                                        evidence['round'], scope=execution_scope(task),
                                        evidence=evidence,
                                        register_process=_register,
                                        worker=job['worker'])
        except RunnerError as exc:
            # Classify against remote truth, never by shell exit code alone.
            known = getattr(exc, 'known_stopped', False)
            try:
                remote_merged = self.github.is_merged(task['project'], repo, evidence['pr'])
            except Exception:
                remote_merged = None  # outcome unobservable right now
            if remote_merged is True:
                # A possible remote write succeeded: settled merged, no rerun.
                self.store.settle_manual_merge(task_id, job['id'], 'merged')
                return 200, {'task': global_id(self.node_id, task_id),
                             'action': 'approve_merge', 'accepted': True,
                             'pr': int(evidence['pr'])}
            if known and remote_merged is False \
                    and not self.store.merge_pending(job['id']):
                # Known no-write denial AND no durable remote merge intent:
                # the guard refusal is decisive; restore the waiting candidate.
                self.store.settle_manual_merge(task_id, job['id'], 'refused')
                raise ActionError(409, 'invalid_state', str(exc))
            # Every other RunnerError — including known_stopped with durable
            # remote intent or GitHub OPEN, and any unobservable outcome — is
            # ambiguous: the candidate stays 'merging', and 202 persists the
            # outcome on the idempotency wire (never a separate 409 reconcile).
            self.store.settle_manual_merge(task_id, job['id'], 'ambiguous')
            return 202, {'task': global_id(self.node_id, task_id),
                         'action': 'approve_merge', 'accepted': True,
                         'reconcile': True}
        self.store.settle_manual_merge(task_id, job['id'], 'merged')
        return 200, {'task': global_id(self.node_id, task_id), 'action': 'approve_merge',
                     'accepted': True, 'pr': int(result['pr'])}

    def action_cancel(self, task_id, body):
        with self.store.connection() as db:
            db.execute('BEGIN IMMEDIATE')
            try:
                task = db.execute('SELECT * FROM tasks WHERE id=?', (task_id,)).fetchone()
                if not task:
                    db.execute('ROLLBACK')
                    raise ActionError(404, 'not_found', 'unknown task')
                if task['state'] == 'closed':
                    db.execute('ROLLBACK')
                    raise ActionError(409, 'invalid_state', 'task is already cancelled')
                # Legacy creating: a remote Issue creation may already be in
                # flight — the outcome is unknown, so cancellation is refused.
                if task['state'] == 'creating':
                    db.execute('ROLLBACK')
                    raise ActionError(409, 'invalid_state',
                                      'issue creation may be in flight; reconcile the outcome first')
                # Missing/unknown Feishu binding (dsh tasks are always bound).
                binding_ok = task['binding_state'] == 'bound' and (task['channel'] == 'dsh' or task['thread'])
                if not binding_ok:
                    db.execute('ROLLBACK')
                    raise ActionError(409, 'invalid_state',
                                      'task binding is missing or unknown; resolve the delivery outcome first')
                # Discovery send in flight: outcome unknown, never cancelled.
                if db.execute("SELECT 1 FROM sqlite_master WHERE type='table' AND name='discoveries'").fetchone():
                    sending = db.execute("SELECT 1 FROM discoveries WHERE task_id=? "
                                         "AND state IN ('root_sending','thread_sending')", (task_id,)).fetchone()
                    if sending:
                        db.execute('ROLLBACK')
                        raise ActionError(409, 'invalid_state',
                                          'a discovery send is in flight; its outcome must be reconciled first')
                # A Spec may only be cancelled while it holds no claim in any
                # state: a NULL pid can sit between claim and process launch.
                claim = db.execute('SELECT 1 FROM spec_claims WHERE task_id=?', (task_id,)).fetchone()
                if claim:
                    db.execute('ROLLBACK')
                    raise ActionError(409, 'invalid_state',
                                      'spec has an active or reconciling claim; resolve its outcome first')
                job = db.execute("SELECT * FROM jobs WHERE task_id=? AND state IN ('queued','running','reconcile')",
                                 (task_id,)).fetchone()
                if job and job['state'] != 'queued':
                    db.execute('ROLLBACK')
                    raise ActionError(409, 'invalid_state',
                                      'work is running or awaiting reconciliation; slot is kept')
                if job and (job['pid'] or job['process_marker'] or job['merge_in_progress']):
                    db.execute('ROLLBACK')
                    raise ActionError(409, 'invalid_state',
                                      'queued job already launched a process or merge; reconcile instead')
                if task['state'] not in ('spec', 'queued'):
                    db.execute('ROLLBACK')
                    raise ActionError(409, 'invalid_state',
                                      'task is not in a cancellable pending state')
                if job:
                    cur = db.execute("UPDATE jobs SET state='cancelled' WHERE id=? AND state='queued' "
                                     "AND pid IS NULL AND process_marker IS NULL AND merge_in_progress=0", (job['id'],))
                    if cur.rowcount != 1:
                        db.execute('ROLLBACK')
                        raise ActionError(409, 'invalid_state', 'job state changed during cancellation')
                cur = db.execute("UPDATE tasks SET state='closed' WHERE id=? AND state IN ('spec','queued')",
                                 (task_id,))
                if cur.rowcount != 1:
                    db.execute('ROLLBACK')
                    raise ActionError(409, 'invalid_state', 'task state changed during cancellation')
                db.execute('COMMIT')
            except Exception:
                try:
                    db.execute('ROLLBACK')
                except Exception:
                    pass
                raise
        return 200, None

    def action_retry_discovery(self, task_id, body):
        # DSH promotion attempts use the same durable read-only reconciler;
        # the legacy discovery path below is unchanged.
        if self.dsh_reconcile is not None:
            routed = self.dsh_reconcile(task_id)
            if routed is not None:
                status, payload = routed
                return status, {**payload}
        task = self.store.task(task_id)
        issue = task['issue'] if task else None
        row = None
        if issue:
            with self.store.connection() as db:
                row = db.execute('SELECT * FROM discoveries WHERE issue=?', (issue,)).fetchone()
        if row is None:
            raise ActionError(409, 'invalid_state', 'task has no discovery record to retry')
        if row['state'] == 'unknown':
            # Unknown remote outcome: we cannot prove no Feishu send happened,
            # so we never requeue blindly. Keep the row awaiting reconciliation.
            return 202, {'task': global_id(self.node_id, task_id), 'action': 'retry_discovery',
                         'accepted': True, 'reconcile': True}
        if row['state'] in ('root_sending', 'thread_sending'):
            raise ActionError(409, 'invalid_state',
                              'a discovery send is in flight; its outcome must be reconciled first')
        if row['task_id'] == task_id and row['state'] in ('task', 'root_sent') \
                and row['error'] == 'DeliveryError':
            # Definitive send rejection recorded by Discovery.admit_one: the
            # scheduler keeps its own backoff, so retrying only resets the
            # next_attempt atomically. No new GitHub or Feishu send from here.
            with self.store.connection() as db:
                db.execute('BEGIN IMMEDIATE')
                cur = db.execute("UPDATE discoveries SET next_attempt=0 WHERE issue=? AND task_id=? "
                                 "AND state IN ('task','root_sent') AND error='DeliveryError'",
                                 (issue, task_id))
                db.execute('COMMIT')
            if cur.rowcount != 1:
                raise ActionError(409, 'invalid_state', 'discovery state changed during retry')
            return 202, {'task': global_id(self.node_id, task_id), 'action': 'retry_discovery',
                         'accepted': True, 'reconcile': False}
        raise ActionError(409, 'invalid_state',
                          f'discovery state {row["state"]} has no safe retry path; reconcile via the discovery flow')

    # -- helpers -----------------------------------------------------------

    def _spec_claim(self, task_id):
        with self.store.connection() as db:
            row = db.execute("SELECT * FROM spec_claims WHERE task_id=? AND state='reconcile'",
                             (task_id,)).fetchone()
        return dict(row) if row else None

    def _reconcile_job(self, task_id):
        with self.store.connection() as db:
            row = db.execute("SELECT * FROM jobs WHERE task_id=? AND state='reconcile'", (task_id,)).fetchone()
        return dict(row) if row else None
