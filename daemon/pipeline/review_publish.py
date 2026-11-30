"""Review gate binding & publish verification (#198; Wave + PR shared).

- ``gate_replay_current``: a persisted approval only skips a gate when the
  EXACT reviewed head, its original wave parent (journal lineage — a prior
  approved wave may sit behind a later local HEAD), the current full
  contract fingerprints, the current task revision and the run scope all
  match; stale evidence refuses instead of approving.
- ``verify_publish_gates``: after git preflight and before any publish,
  every adopted wave needs a currently-valid accepted review gate and the
  exact reviewed final head must be HEAD.
- ``attach_review_gate``: mandatory real review gate on the normal daemon
  Wave workflow (a ``PIPELINE_WAVE_GATE_CMD`` diagnostic runs only AFTER
  the mandatory gate, with the exported exact final head); the bare #197
  fixture/diagnostic path is unchanged.
"""
import json
import os
import subprocess

from pipeline.review_gate import ReviewGate
from pipeline.review_runtime import db_identity, legacy_contract_fingerprint
from pipeline.wave_journal import WaveHoldError


def gate_replay_current(gate_row, expected_head, apply_record, contract_fp,
                        legacy_fp, scope, identity):
    if not gate_row or gate_row.get('head') != expected_head:
        return False
    try:
        review = (json.loads(gate_row.get('evidence') or '{}')
                  .get('review') or {})
    except (ValueError, AttributeError):
        return False
    if not review.get('approved') or review.get('head') != expected_head:
        return False
    if apply_record and review.get('diff_base') != apply_record['parent_head']:
        return False
    if review.get('contract_fingerprint') != contract_fp or \
            review.get('legacy_contract_fingerprint') != legacy_fp:
        return False
    if review.get('worktree_scope') != scope:
        return False
    if identity and review.get('job_identity') != identity:
        return False
    return True


def verify_publish_gates(executor, head):
    ex = executor
    adopted = [a for a in ex.store.applies(ex.run_id) if a['adopted']]
    if not adopted:
        return
    legacy = legacy_contract_fingerprint(ex.work)
    identity = db_identity(ex.store.path, ex.job_id, required=bool(ex.job_id))
    last = None
    for apply in adopted:
        row = ex.store.gate_passed(ex.run_id, apply['wave'])
        if not gate_replay_current(row, apply['proposal_head'], apply,
                                   ex.contract_fp, legacy, str(ex.wt),
                                   identity):
            raise WaveHoldError(
                f'wave {apply["wave"]} has no currently-valid accepted review '
                f'gate at {apply["proposal_head"]}; refusing to publish stale '
                'evidence')
        last = row
    review = json.loads((last or {}).get('evidence') or '{}').get('review') or {}
    if review.get('head') != head:
        raise WaveHoldError(
            f'preflight moved the reviewed head ({review.get("head")} -> '
            f'{head}); holding before publish')


def attach_review_gate(executor, daemon=False):
    if executor.gate is not None:
        return executor
    command = os.environ.get('PIPELINE_WAVE_GATE_CMD')
    if command and not daemon:
        return executor  # bare #197 / diagnostic-only path unchanged
    gate = ReviewGate(executor).gate
    if not command:
        executor.gate = gate
        return executor

    def gated(wave_index, head, evidence):
        result = gate(wave_index, head, evidence)
        final = result['head'] if isinstance(result, dict) else head
        proc = subprocess.run([command], shell=True, capture_output=True,
                              text=True,
                              env={**os.environ,
                                   'PIPELINE_WAVE_GATE_WAVE': str(wave_index),
                                   'PIPELINE_WAVE_GATE_HEAD': final,
                                   'PIPELINE_WAVE_GATE_EVIDENCE':
                                       json.dumps(evidence)})
        if proc.returncode != 0:
            executor.store.finish_run(executor.run_id, 'failed',
                                      {'reason': f'diagnostic gate held at '
                                                 f'wave {wave_index}'})
            raise WaveHoldError(
                f'diagnostic gate held at wave {wave_index}: '
                f'{proc.stdout.strip()} {proc.stderr.strip()}')
        return result
    executor.gate = gated
    return executor
