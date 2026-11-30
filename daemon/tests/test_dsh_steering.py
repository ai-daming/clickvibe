"""Steering / scope-change tests for the #190 control plane (split from the
intake+promotion suite; fixtures come from dsh_control_fixture)."""
from pipeline.steering import SteeringStore

from dsh_control_fixture import DshControlFixture, NODE, request


class DshSteeringTest(DshControlFixture):

    def test_soft_steering_durable_without_invalidation(self):
        task = self.running_task(1)
        revision = task['revision']
        status, result = request(self.port, 'POST', f'/api/v1/tasks/{NODE}:t-{task["id"]}/steer',
                                 {'kind': 'steering', 'text': '日志统一走 pino'})
        self.assertEqual(status, 202)
        self.assertEqual(result['kind'], 'steering')
        self.assertIn('accepted_at', result)
        after = self.store.task(task['id'])
        self.assertEqual(after['revision'], revision)  # current runner undisturbed
        steering = SteeringStore(self.store)
        pending = steering.pending(task['id'], kind='steering')
        self.assertEqual(len(pending), 1)
        self.assertTrue(steering.claim(pending[0]['id']))
        self.assertTrue(steering.mark_applied(pending[0]['id'], 2))
        notes = steering.notes(task['id'])
        self.assertEqual(notes[0]['state'], 'applied')
        self.assertEqual(notes[0]['applied_wave'], 2)
        # refused when no active runner
        with self.store.connection() as db:
            db.execute('DELETE FROM spec_claims WHERE task_id=?', (task['id'],))
        status, err = request(self.port, 'POST', f'/api/v1/tasks/{NODE}:t-{task["id"]}/steer',
                              {'kind': 'steering', 'text': 'x'})
        self.assertEqual(status, 409)
        self.assertEqual(err['error']['code'], 'invalid_state')

    def test_scope_change_bumps_revision_and_invalidates_jobs(self):
        task = self.running_task(2, with_job=True)
        revision = task['revision']
        with self.store.connection() as db:
            db.execute("INSERT INTO jobs(task_id,issue,revision,state) VALUES(?,?,1,'queued')",
                       (task['id'], f'acme/app#{202}'.lower()))
        status, result = request(self.port, 'POST', f'/api/v1/tasks/{NODE}:t-{task["id"]}/steer',
                                 {'kind': 'scope_change', 'text': '本期不做移动端'})
        self.assertEqual(status, 202)
        after = self.store.task(task['id'])
        self.assertEqual(after['revision'], revision + 1)
        self.assertEqual(after['state'], 'spec')       # respec, contract cleared
        self.assertIsNone(after['contract'])
        self.assertEqual(after['retry_after'], 0)
        steering = SteeringStore(self.store)
        self.assertEqual(len(steering.pending(task['id'], kind='scope_change')), 1)
        with self.store.connection() as db:
            jobs = [dict(r) for r in db.execute('SELECT id,state FROM jobs ORDER BY id')]
        queued = [j for j in jobs if j['id'] != 1]
        self.assertEqual(queued[0]['state'], 'superseded')  # stale queued job gone
        running = [j for j in jobs if j['id'] == 1][0]
        self.assertEqual(running['state'], 'running')       # keeps its slot
        self.assertFalse(self.store.may_merge(1))           # old revision cannot merge

    def test_scope_merge_race_is_explicitly_refused(self):
        task = self.running_task(3, with_job=True)
        revision = task['revision']
        with self.store.connection() as db:
            db.execute('UPDATE jobs SET merge_in_progress=1 WHERE task_id=?', (task['id'],))
        status, err = request(self.port, 'POST', f'/api/v1/tasks/{NODE}:t-{task["id"]}/steer',
                              {'kind': 'scope_change', 'text': '范围调整'})
        self.assertEqual(status, 409)
        self.assertEqual(err['error']['code'], 'conflict')
        after = self.store.task(task['id'])
        self.assertEqual(after['revision'], revision)  # nothing applied
        steering = SteeringStore(self.store)
        self.assertEqual(steering.notes(task['id']), [])  # not stored, never applied later
        # durable merged watch also refuses
        with self.store.connection() as db:
            db.execute('UPDATE jobs SET merge_in_progress=0 WHERE task_id=?', (task['id'],))
            db.execute('''CREATE TABLE IF NOT EXISTS issue_watches (
                task_id INTEGER PRIMARY KEY, snapshot TEXT, tracking INTEGER,
                merged INTEGER NOT NULL DEFAULT 0, history_recovery INTEGER NOT NULL DEFAULT 0)''')
            db.execute('INSERT INTO issue_watches(task_id,snapshot,tracking,merged) '
                       'VALUES(?,?,0,1)', (task['id'], '{}'))
        status, err = request(self.port, 'POST', f'/api/v1/tasks/{NODE}:t-{task["id"]}/steer',
                              {'kind': 'scope_change', 'text': '范围调整'})
        self.assertEqual(status, 409)
        self.assertEqual(err['error']['code'], 'conflict')

    def test_scope_allowed_on_queued_and_spec_note_in_transcript(self):
        req = {'channel': 'dsh', 'bot': 'dsh', 'tenant': 'dsh', 'chat': 's-q',
               'message': 'dsh-session:s-q', 'sender': 'dsh', 'project': 'p', 'text': '需求'}
        task, _ = self.store.begin(req)
        with self.store.connection() as db:
            db.execute("UPDATE tasks SET binding_state='bound',issue='acme/app#250',"
                       "repository='acme/app',state='queued' WHERE id=?", (task['id'],))
            db.execute("INSERT INTO jobs(task_id,issue,revision,state) VALUES(?,?,1,'queued')",
                       (task['id'], 'acme/app#250'))
        status, _ = request(self.port, 'POST', f'/api/v1/tasks/{NODE}:t-{task["id"]}/steer',
                            {'kind': 'scope_change', 'text': '裁剪范围'})
        self.assertEqual(status, 202)
        # scope notes are readable through the Store transcript for Spec
        transcript = self.store.transcript(task['id'])
        self.assertIn('scope_change', transcript)
        self.assertIn('裁剪范围', transcript)
        steering = SteeringStore(self.store)
        # soft notes are pending until a wave consumes them
        self.assertEqual(steering.pending(task['id'], kind='steering'), [])


if __name__ == '__main__':
    import unittest
    unittest.main()
