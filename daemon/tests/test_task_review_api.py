"""Fixture unit tests for the #198 review report projection.

Pure SQLite fixtures (Store + DshOutcomes timeline schema + an agreed
review_reports table), no backend or HTTP: TaskView detail projection,
task_signature stamping, pr.review trust rules, Wave/PR historical marking,
report truth normalization and legacy-table absence.
"""
import json
import tempfile
import unittest
from pathlib import Path

from pipeline.api.serialize import TaskView
from pipeline.api.observations import task_signature
from pipeline.core import Store
from pipeline.dsh_outcomes import DshOutcomes

REVIEW_TABLE = '''
    CREATE TABLE IF NOT EXISTS review_reports (
      id INTEGER PRIMARY KEY, task_id INTEGER NOT NULL, job_id INTEGER, run_id INTEGER,
      scope TEXT NOT NULL, wave INTEGER, pr TEXT, round INTEGER NOT NULL DEFAULT 1,
      base TEXT, head TEXT, contract TEXT, task_revision INTEGER,
      verdict TEXT NOT NULL, data TEXT, markdown TEXT, updated_at TEXT NOT NULL)
'''

HEAD_R1 = 'a' * 40
HEAD_R2 = 'b' * 40
HEAD_WAVE = 'c' * 40
CONTRACT = 'd' * 40


def insert_task(db):
    cur = db.execute(
        '''INSERT INTO tasks(channel,bot,tenant,chat,request_message,requester,initiator,
           project,request_text,state,issue,repository,binding_state,revision,pr)
           VALUES('dsh','b','t','c','m','r','i','acme/app','do it','waiting',
           'acme/app#198','acme/app','bound',3,'91')''')
    return cur.lastrowid


def insert_candidate(db, task_id, pr='91', head=HEAD_R2, task_revision=3):
    db.execute('''INSERT INTO manual_candidates(task_id,job_id,pr,head,base,round,
        contract_digest,task_revision,state,updated_at)
        VALUES(?,?,?,?,?,?,?,?,?,?)''',
        (task_id, 1, pr, head, 'main', 2, CONTRACT, task_revision,
         'ready_to_merge', '2026-02-14T09:00:00Z'))


def insert_report(db, task_id, **kw):
    row = dict(task_id=task_id, job_id=None, run_id=None, scope='pr', wave=None,
               pr='91', round=1, base='main', head=HEAD_R1, contract=CONTRACT,
               task_revision=3, verdict='APPROVE', data=None, markdown=None,
               updated_at='2026-02-14T08:00:00Z')
    row.update(kw)
    cols = ','.join(row)
    marks = ','.join('?' * len(row))
    return db.execute(f'INSERT INTO review_reports({cols}) VALUES({marks})',
                      list(row.values())).lastrowid


class TaskReviewApiTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.store = Store(Path(self.tmp.name) / 'db.sqlite3')
        # Timeline schema (dsh_spec_outcomes) is part of TaskView projection.
        DshOutcomes(self.store)
        with self.store.connection() as db:
            db.execute(REVIEW_TABLE)
            self.task_id = insert_task(db)

    def tearDown(self):
        self.tmp.cleanup()

    def view(self):
        return TaskView(self.store, 'node-a', 2)

    def detail(self):
        return self.view().detail(self.task_id)

    # -- observation stamp ---------------------------------------------------

    def test_signature_changes_with_report_stamp(self):
        row = self.store.task(self.task_id)
        base = task_signature(row, None, None, None, [])
        stamped = task_signature(row, None, None, None, [], review='7:2026-02-14T08:00:00Z')
        self.assertNotEqual(base, stamped)

    def test_legacy_without_table_projects_nothing(self):
        with self.store.connection() as db:
            db.execute('DROP TABLE review_reports')
        detail = self.detail()
        self.assertIsNone(detail.get('review'))
        self.assertIsNone(detail.get('pr'))

    def test_new_report_bumps_public_revision(self):
        first = self.detail()
        with self.store.connection() as db:
            insert_report(db, self.task_id, round=2, head=HEAD_R2, verdict='APPROVE',
                          data=json.dumps({'approved': True}),
                          updated_at='2026-02-14T09:00:00Z')
        second = self.detail()
        self.assertGreater(second['revision'], first['revision'])

    # -- PR details + pr.review trust ----------------------------------------

    def test_pr_details_recreated_and_review_history(self):
        with self.store.connection() as db:
            insert_report(db, self.task_id, scope='wave', wave=2, pr=None, round=1,
                          head=HEAD_WAVE, verdict='APPROVE', task_revision=3,
                          data=json.dumps({'approved': True,
                                           'findings': [{'severity': 'low', 'summary': '小问题',
                                                         'location': 'src/a.py:1',
                                                         'files': ['src/a.py', '/abs/artifact.log'],
                                                         'contract_anchor': 'S-1'}]}))
            insert_report(db, self.task_id, round=1, head=HEAD_R1, verdict='CHANGES_REQUIRED',
                          data=json.dumps({'summary': '缺并发保护',
                                           'report_url': 'https://github.com/acme/app/pull/91#issuecomment-1'}))
            insert_report(db, self.task_id, round=2, head=HEAD_R2, verdict='APPROVE',
                          data=json.dumps({'approved': True,
                                           'checks': [{'command': 'pnpm test', 'status': 'pass', 'exit': 0}],
                                           'tests': [{'command': 'pnpm e2e', 'status': 'pass', 'exit': 0}]}))
        detail = self.detail()
        # PR details recreated from the validated number/head + canonical URL.
        pr = detail['pr']
        self.assertEqual(pr['number'], 91)
        self.assertEqual(pr['url'], 'https://github.com/acme/app/pull/91')
        self.assertEqual(pr['head_sha'], HEAD_R2)
        self.assertFalse(pr['merged'])  # authoritative merged state only
        review = pr['review']
        # Rounds count corrective distinct-head attempts at the current task
        # revision.
        self.assertEqual(review['rounds'], 2)
        self.assertEqual(review['verdict'], 'approve')
        self.assertEqual(review['evidence'][0]['verdict'], 'approve')
        self.assertNotIn('historical', review['evidence'][0])
        # The round-1 record sits on the old corrective head: it stays
        # queryable but is historical — old green never reads as current.
        self.assertEqual(review['evidence'][1]['verdict'], 'request_changes')
        self.assertTrue(review['evidence'][1]['historical'])
        # Legacy report_url preserved only when a safe canonical http(s) URL.
        self.assertEqual(review['evidence'][1]['report_url'],
                         'https://github.com/acme/app/pull/91#issuecomment-1')
        self.assertNotIn('reports', review)  # no extraneous reports key
        history = detail['review']['history']
        # Wave scope first; structured report sanitized into the detail.
        self.assertEqual(history[0]['scope'], 'wave')
        self.assertEqual(history[0]['report']['approved'], True)
        self.assertEqual(history[0]['report']['findings'][0]['contract_anchor'], 'S-1')
        # Absolute artifact paths never reach the projection.
        self.assertEqual(history[0]['report']['findings'][0]['files'], ['src/a.py'])
        # Public Markdown rendered from the sanitized projection with the
        # exact reviewing SHA; the raw archive text stays operator-local.
        self.assertIn(f'`{HEAD_WAVE}`', history[0]['markdown'])
        self.assertNotIn('/abs/artifact.log', history[0]['markdown'])
        pr_rounds = [h for h in history if h['scope'] == 'pr']
        self.assertTrue(pr_rounds[0]['historical'])  # old corrective head
        self.assertFalse(pr_rounds[1].get('historical'))
        # checks/tests are distinguished and typed.
        self.assertEqual(history[-1]['report']['tests'][0]['command'], 'pnpm e2e')

    def test_revision_mismatch_and_invalid_evidence_rejected(self):
        with self.store.connection() as db:
            # Old task revision -> historical even though head matches.
            insert_report(db, self.task_id, task_revision=2, verdict='APPROVE',
                          data=json.dumps({'approved': True}))
            # Malformed head + nonpositive PR number: never current evidence.
            insert_report(db, self.task_id, pr='-7', head='zz', task_revision=3,
                          verdict='APPROVE', data=json.dumps({'approved': True}))
        detail = self.detail()
        self.assertTrue(detail['review']['history'][0]['historical'])
        # Without any trusted current evidence, no pr object is invented.
        self.assertNotIn('pr', detail)

    def test_report_truth_normalization_downgrades_green(self):
        # Stored APPROVE without approved:true -> not published as approve.
        with self.store.connection() as db:
            insert_report(db, self.task_id, round=1, head=HEAD_R1, verdict='APPROVE',
                          data=json.dumps({'summary': '声称通过'}))
        review = self.detail()['pr']['review']
        self.assertEqual(review['verdict'], 'request_changes')
        self.assertEqual(review['evidence'][0]['verdict'], 'request_changes')
        # Stored APPROVE with drift -> also downgraded; drift stays visible.
        with self.store.connection() as db:
            insert_report(db, self.task_id, round=2, head=HEAD_R2, verdict='APPROVE',
                          data=json.dumps({'approved': True,
                                           'post_review_drift': {'detected': True}}))
        review = self.detail()['pr']['review']
        self.assertEqual(review['verdict'], 'request_changes')
        self.assertEqual(review['evidence'][0]['verdict'], 'request_changes')
        self.assertIn('post_review_drift', self.detail()['review']['history'][-1]['report'])

    # -- historical Wave rounds ----------------------------------------------

    def test_old_wave_head_and_revision_marked_historical(self):
        with self.store.connection() as db:
            # Old revision wave: historical.
            insert_report(db, self.task_id, scope='wave', wave=1, pr=None,
                          head=HEAD_WAVE, task_revision=2, verdict='APPROVE',
                          data=json.dumps({'approved': True}))
            # Current wave round on the current revision: current.
            insert_report(db, self.task_id, scope='wave', wave=2, pr=None,
                          head=HEAD_WAVE, task_revision=3, verdict='WAIT',
                          data=json.dumps({'hold_reason': '等待测试窗口'}))
        history = self.detail()['review']['history']
        self.assertTrue(history[0]['historical'])
        self.assertFalse(history[1].get('historical'))
        # WAIT (canceled/hold) keeps its real verdict — never rendered green.
        self.assertEqual(history[1]['verdict'], 'unmerged')
        self.assertEqual(history[1]['report']['hold_reason'], '等待测试窗口')
        self.assertNotIn('approved', history[1]['report'])

    # -- exact #191 candidate stays authoritative ------------------------------

    def test_stale_pr_head_yields_to_exact_current_candidate(self):
        with self.store.connection() as db:
            insert_candidate(db, self.task_id)
            # Same-revision report but stale head != candidate head: historical,
            # and it must NOT become the current PR head or verdict.
            insert_report(db, self.task_id, round=1, head=HEAD_R1, verdict='APPROVE',
                          data=json.dumps({'approved': True}))
        detail = self.detail()
        pr = detail['pr']
        # Candidate evidence is authoritative for head/merged.
        self.assertEqual(pr['head_sha'], HEAD_R2)
        self.assertFalse(pr['merged'])
        # No exact-head record at the current revision: no verdict invented.
        self.assertNotIn('review', pr)
        history = detail['review']['history'][-1]
        self.assertTrue(history['historical'])
        self.assertEqual(history['head'], HEAD_R1)

    def test_acceptance_drift_hotfix_shapes_projected(self):
        # contract_acceptance is a plain string; post_review_drift a list of
        # strings; the hotfix journal dict projects ONLY its sanitized actions
        # list; the public Markdown renders acceptance + hotfix actions.
        with self.store.connection() as db:
            insert_report(db, self.task_id, round=1, head=HEAD_R1,
                          verdict='CHANGES_REQUIRED',
                          data=json.dumps({
                              'approved': False,
                              'contract_acceptance': 'S-1 通过；S-2 未实现',
                              'post_review_drift': [],
                              'hotfix': {'intent': 'pr-hotfix-applied',
                                         'round': 1, 'head': HEAD_R2,
                                         'actions': [
                                             {'chunk': 'wave-schema',
                                              'session_id': 's-1',
                                              'resumed': True,
                                              'head': HEAD_R2, 'round': 1},
                                             {'intent': 'private-only'}]},
                              'unroutable': [{'finding': 'F1',
                                              'file': 'src/x.py',
                                              'reason': 'no chunk owns this file'}]}))
        history = self.detail()['review']['history'][-1]
        report = history['report']
        self.assertEqual(report['contract_acceptance'], 'S-1 通过；S-2 未实现')
        self.assertEqual(report.get('post_review_drift', []), [])
        actions = report['hotfix']
        self.assertEqual(len(actions), 1)
        self.assertEqual(actions[0]['chunk'], 'wave-schema')
        self.assertEqual(actions[0]['head'], HEAD_R2)
        self.assertEqual(report['unroutable'][0]['file'], 'src/x.py')
        self.assertIn('契约验收: S-1 通过', history['markdown'])
        self.assertIn('热修: chunk `wave-schema`', history['markdown'])
        self.assertIn('无法路由: src/x.py', history['markdown'])
        self.assertNotIn('private-only', history['markdown'])

    def test_drift_list_blocks_green_and_stays_visible(self):
        # A drift LIST (not the legacy dict) also downgrades a stored APPROVE.
        with self.store.connection() as db:
            insert_report(db, self.task_id, round=2, head=HEAD_R2, verdict='APPROVE',
                          data=json.dumps({'approved': True,
                                           'post_review_drift': ['base moved']}))
        review = self.detail()['pr']['review']
        self.assertEqual(review['verdict'], 'request_changes')
        self.assertEqual(self.detail()['review']['history'][-1]['report']['post_review_drift'],
                         ['base moved'])


if __name__ == '__main__':
    unittest.main()
