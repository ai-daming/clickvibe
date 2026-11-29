"""Report PRs merged outside the service while a project uses manual policy."""
import hashlib
from pipeline.reporting import merge_report


def check_waiting(tasks, outbox, is_merged, details=None, watch=None):
    count=0
    for task in tasks.waiting_tasks():
        if not tasks.conversation_ready(task['id']): continue
        repo=task['issue'].rsplit('#',1)[0]
        try:
            merged=is_merged(task['project'],repo,task['pr'])
        except Exception:
            continue
        if merged:
            if watch:
                try:
                    result=watch.check_merged(task['id'])
                    if result not in ('unchanged','untracked') and task['state']=='waiting': continue
                except Exception:
                    continue
            key=hashlib.sha256(f"external-merge:{task['id']}:{task['pr']}".encode()).hexdigest()[:40]
            if task['state']!='waiting':
                tasks.mark_external_merged_with_changes(task['id'],task['pr'],key)
                continue
            message=merge_report(task['project'],repo,task['pr'],details)
            count+=int(tasks.mark_external_merged(task['id'],task['pr'],key,message))
    return count


def poll_manual_candidates(tasks, github):
    """Read-only poll of durable manual-merge candidates (#191).

    Marks ready_to_merge only when the exact reviewed PR/head/base still
    matches live GitHub, the required CI is verifiably green, and the local
    task contract/revision still matches the recorded evidence. Unknown
    outcomes skip the round (no state change); a moved head/base or closed PR
    supersedes. An already-ready candidate is demoted whenever its evidence
    can no longer be trusted green: a known red/pending regression, or CI/refs
    becoming unobservable this round. An in-flight ('merging') approval is NEVER touched here: an
    OPEN PR can be observed while a live merge request is in flight, so crash
    recovery happens only for an already-reconciled job whose remote PR is
    confirmed MERGED (the existing process-marker reconciliation conservatively
    owns everything else; no auto re-merge)."""
    marked=0
    for row in tasks.manual_candidates():
        task=tasks.task(row['task_id'])
        if not task:
            continue
        repo=task['issue'].rsplit('#',1)[0]
        evidence={'pr':row['pr'],'head':row['head'],'base':row['base'],
                  'round':row['round'],'contract':row['contract_digest']}
        if row['state']=='merging':
            # Crash recovery: only an already-reconciled job with remote-confirmed
            # MERGED is settled; a live or unreconciled attempt is left alone.
            # No local revision skip here: core's settle gate (revision+contract
            # identity) preserves 'unknown' for changed scopes and only
            # finalizes the task when the scope is identical, so a confirmed
            # merge always settles the job/intent.
            with tasks.connection() as db:
                job=db.execute('SELECT state FROM jobs WHERE id=?',(row['job_id'],)).fetchone()
            if not job or job['state']!='reconcile':
                continue
            try:
                refs=github.pr_refs(task['project'],repo,row['pr'])
            except Exception:
                continue
            if refs['state']=='MERGED':
                tasks.settle_manual_merge(row['task_id'],row['job_id'],'merged')
            continue
        if task['revision']!=row['task_revision'] or task['contract']!=row['task_contract_text']:
            continue  # local contract/revision drifted: not mergeable until rerun
        try:
            refs=github.pr_refs(task['project'],repo,row['pr'])
        except Exception:
            # Refs unobservable this round: never guess. An existing ready
            # candidate can no longer be trusted green — demote it.
            if row['state']=='ready_to_merge':
                tasks.demote_ready_to_merge(row['task_id'])
            continue
        if refs['state']=='MERGED':
            continue  # external merge: existing check_waiting/recovery owns it
        if refs['state']!='OPEN' or refs['head']!=row['head'] or refs['base']!=row['base']:
            tasks.supersede_manual_candidate(row['task_id'])
            continue
        try:
            checks=github.required_checks(task['project'],repo,row['pr'])
        except Exception:
            # CI unobservable: an existing ready candidate can no longer be
            # trusted green; demote it. Never mark ready on unprovable CI.
            if row['state']=='ready_to_merge':
                tasks.demote_ready_to_merge(row['task_id'])
            continue  # provider unknown: pending/unprovable is not green
        # An unambiguous "no required checks" provider result is neutral green;
        # any known non-pass bucket is red for readiness purposes.
        green=all(c.get('bucket')=='pass' for c in checks)
        if not green:
            # Known red/pending/skipping regression: demote a ready candidate.
            if row['state']=='ready_to_merge':
                tasks.demote_ready_to_merge(row['task_id'])
            continue
        # Re-read the full refs AFTER the CI check: between the two reads the
        # PR may have moved or closed, and readiness is only ever granted on
        # freshly observed, unchanged refs (never on stale or unverifiable
        # evidence from the pre-CI read).
        try:
            refs=github.pr_refs(task['project'],repo,row['pr'])
        except Exception:
            # Refs unobservable at decision time: never guess. An existing
            # ready candidate can no longer be trusted green — demote it.
            if row['state']=='ready_to_merge':
                tasks.demote_ready_to_merge(row['task_id'])
            continue
        if refs['state']!='OPEN' or refs['head']!=row['head'] or refs['base']!=row['base']:
            tasks.supersede_manual_candidate(row['task_id'])
            continue
        if tasks.mark_ready_to_merge(row['task_id'],evidence):
            marked+=1
    return marked
