"""End-to-end tests for the #190 DSH intake + promotion control plane.

Real loopback HTTP API + temporary SQLite + fakes; no live GitHub, no Feishu.
Covers: intake lifecycle and schema, idempotent duplicate create, explicit
issue adoption, partial create / parent-association retries across SQLite
reopen (read-only reconcilers), the exact intake_id ownership lookup, and
admission gating. Steering/scope-change tests live in test_dsh_steering.py.
"""
from dsh_control_fixture import DshControlFixture, NODE, request, request_full


class DshIntakeControlTest(DshControlFixture):

    # -- intake lifecycle ------------------------------------------------------

    def test_intake_lifecycle_create_message_promote(self):
        status, intake = self.create_intake()
        self.assertEqual(status, 201)
        self.assertEqual(intake['channel'], 'dsh')
        self.assertEqual(intake['dsh_session_id'], 'dsh-1')
        self.assertEqual(intake['repo'], 'acme/app')
        self.assertEqual(intake['status'], 'collecting')
        # stable creation time across appends
        created_at = intake['created_at']
        # contract validation
        status, err = request(self.port, 'POST', '/api/v1/intakes', {'channel': 'dsh',
                                                                     'repo': 'acme/app'})
        self.assertEqual(status, 400)
        status, err = request(self.port, 'POST', '/api/v1/intakes',
                              {'channel': 'feishu', 'repo': 'acme/app'})
        self.assertEqual(status, 400)  # Feishu ids rejected on DSH HTTP writes
        status, err = request(self.port, 'POST', '/api/v1/intakes',
                              {'channel': 'dsh', 'dsh_session_id': 'x', 'repo': 'other/repo'})
        self.assertEqual(status, 400)

        status, message = request(self.port, 'POST', '/api/v1/intakes/1/messages',
                                  {'author': 'alice', 'text': 'OAuth 登录',
                                   'attachments': [{'name': 'a.png', 'url': 'https://x/a.png'}]})
        self.assertEqual(status, 201)
        self.assertEqual(message['seq'], 1)
        status, message = request(self.port, 'POST', '/api/v1/intakes/1/messages',
                                  {'author': 'bob', 'text': '补充：需要登出'})
        self.assertEqual(message['seq'], 2)
        status, err = request(self.port, 'POST', '/api/v1/intakes/999/messages',
                              {'author': 'a', 'text': 't'})
        self.assertEqual(status, 404)

        status, result = request(self.port, 'POST', '/api/v1/intakes/1/promote',
                                 {'title': 'feat: OAuth'})
        self.assertEqual(status, 201)
        self.assertEqual(result['status'], 'enqueued')
        self.assertIsNotNone(result['task'])
        self.assertIsNotNone(result['issue'])
        self.assertIsNone(result['parent_issue'])
        task = self.store.task(int(result['task']['local_id'][2:]))
        self.assertEqual(task['channel'], 'dsh')
        self.assertEqual(task['dsh_session_id'], 'dsh-1')
        self.assertEqual(task['binding_state'], 'bound')
        self.assertEqual(task['state'], 'spec')  # admitted only after snapshot settles
        self.assertEqual(task['issue'], result['issue']['owner'] + '/' +
                         result['issue']['repo'] + '#' +
                         str(result['issue']['number']))
        # content frozen once promote started
        status, err = request(self.port, 'POST', '/api/v1/intakes/1/messages',
                              {'author': 'a', 'text': 't'})
        self.assertEqual(status, 409)
        self.assertEqual(err['error']['code'], 'invalid_state')
        # attachment URL retained on the issue body path (readback)
        self.assertIn('https://x/a.png', self.github.created[0]['body'])
        # stable creation time preserved on the frozen intake
        status, snapshot = request(self.port, 'GET',
                                   '/api/v1/tasks?intake_id=1&repo=acme/app')
        self.assertEqual(snapshot['intakes'][0]['created_at'], created_at)

    def test_create_idempotent_duplicate_session(self):
        status, first = self.create_intake(session='dsh-9')
        status, second = self.create_intake(session='dsh-9')
        self.assertEqual(status, 201)
        self.assertEqual(first['id'], second['id'])
        self.assertEqual(first['created_at'], second['created_at'])
        # same session never silently rewritten to another canonical repo
        status, err = self.create_intake(session='dsh-9', repo='acme/other')
        self.assertEqual(status, 409)
        # Repeating Create for the known session (new key / no key) after a
        # message with attachment still returns the same intake id and the
        # full persisted message, not a 500.
        status, message = request(self.port, 'POST', '/api/v1/intakes/1/messages',
                                  {'author': 'alice', 'text': 'OAuth 登录',
                                   'attachments': [{'name': 'a.png', 'url': 'https://x/a.png'}]})
        self.assertEqual(status, 201)
        status, again = self.create_intake(session='dsh-9')
        self.assertEqual(status, 201)
        self.assertEqual(again['id'], first['id'])
        self.assertEqual(again['created_at'], first['created_at'])
        self.assertEqual(len(again['messages']), 1)
        self.assertEqual(again['messages'][0]['author'], 'alice')
        self.assertEqual(again['messages'][0]['attachments'],
                         [{'name': 'a.png', 'url': 'https://x/a.png'}])

    def test_repeated_promote_reuses_issue_and_task(self):
        self.create_intake(session='dsh-2')
        _, first = request(self.port, 'POST', '/api/v1/intakes/1/promote', {'title': 't1'})
        _, second = request(self.port, 'POST', '/api/v1/intakes/1/promote', {'title': 't1'})
        self.assertEqual(first['issue'], second['issue'])
        self.assertEqual(first['task'], second['task'])
        self.assertEqual(len(self.github.created), 1)
        # terminal replay of the settled attempt gets Idempotent-Replay
        _, resp_headers, third = request_full(self.port, 'POST', '/api/v1/intakes/1/promote',
                                              {'title': 't1'})
        self.assertEqual(third['issue'], first['issue'])
        self.assertEqual(resp_headers.get('Idempotent-Replay'), 'true')
        # different payload on a settled attempt is a conflict
        status, err = request(self.port, 'POST', '/api/v1/intakes/1/promote',
                              {'title': 'different'})
        self.assertEqual(status, 409)
        self.assertEqual(err['error']['code'], 'idempotency_key_conflict')

    def test_promote_parent_missing_and_owner_mismatch(self):
        self.create_intake(session='dsh-3')
        status, err = request(self.port, 'POST', '/api/v1/intakes/1/promote',
                              {'title': 'x', 'parent_issue': {'owner': 'acme', 'repo': 'app',
                                                              'number': 999}})
        self.assertEqual(status, 409)
        self.assertEqual(err['error']['code'], 'invalid_state')
        status, err = request(self.port, 'POST', '/api/v1/intakes/1/promote',
                              {'title': 'x', 'parent_issue': {'owner': 'other', 'repo': 'app',
                                                              'number': 5}})
        self.assertEqual(status, 400)
        self.assertEqual(len(self.github.created), 0)  # refused before any effect

    def test_promote_with_parent_association_and_readback(self):
        self.create_intake(session='dsh-4')
        status, result = request(self.port, 'POST', '/api/v1/intakes/1/promote',
                                 {'title': 't', 'assignee_node': NODE,
                                  'parent_issue': {'owner': 'acme', 'repo': 'app',
                                                   'number': 187}})
        self.assertEqual(status, 201)
        self.assertEqual(result['parent_issue']['number'], 187)
        child = f"{result['issue']['owner']}/{result['issue']['repo']}#{result['issue']['number']}"
        self.assertEqual(self.parent_link.children['acme/app#187'], {child})
        ident = int(result['task']['local_id'][2:])
        status, detail = request(self.port, 'GET',
                                 f'/api/v1/tasks/{result["task"]["global_task_id"]}')
        self.assertEqual(detail['parent_issue']['number'], 187)
        self.assertEqual(detail['dsh_session_id'], 'dsh-4')
        # settled parent and session are observable even without state change:
        # the observation signature moved for the fresh task.
        self.assertIsNotNone(detail['revision'])

    def test_parent_write_unknown_readonly_retry_after_reopen(self):
        self.parent_link.fail_once = 1
        self.create_intake(session='dsh-5')
        status, first = request(self.port, 'POST', '/api/v1/intakes/1/promote',
                                {'title': 't',
                                 'parent_issue': {'owner': 'acme', 'repo': 'app',
                                                  'number': 187}})
        self.assertEqual(status, 202)
        self.assertEqual(first['status'], 'reconcile')
        self.assertEqual(first['parent_issue']['number'], 187)
        self.assertIsNotNone(first['issue'])  # known child context preserved
        # Retry after restart: parent_state=unknown -> read-only verify only.
        self.server.shutdown()
        self._start()
        status, second = request(self.port, 'POST', '/api/v1/intakes/1/promote',
                                 {'title': 't',
                                  'parent_issue': {'owner': 'acme', 'repo': 'app',
                                                   'number': 187}})
        self.assertEqual(status, 202)  # write outcome still unknown
        self.assertIsNotNone(second['issue'])
        # Simulate the write having actually landed remotely: verify settles it.
        self.parent_link.children['acme/app#187'].add(
            f"{first['issue']['owner']}/{first['issue']['repo']}#{first['issue']['number']}")
        status, third = request(self.port, 'POST', '/api/v1/intakes/1/promote',
                                {'title': 't',
                                 'parent_issue': {'owner': 'acme', 'repo': 'app',
                                                  'number': 187}})
        self.assertEqual(status, 201)
        # only one association write was ever attempted
        self.assertEqual(len(self.parent_link.calls), 1)
        # a second task was never created
        self.assertEqual(len([t for t in [self.store.task(1), self.store.task(2),
                                          self.store.task(3)] if t and t['issue']]), 1)

    def test_link_crash_between_claim_and_post_is_readonly_on_retry(self):
        # A process crash between the atomic link claim and the POST leaves
        # parent_state NULL — treated as possibly in-flight: the retry only
        # verifies read-only, it never re-issues the association write.
        original = self.parent_link.ensure

        def crash_once(project, child, parent):
            self.parent_link.ensure = original  # restore before raising
            raise RuntimeError('process crashed')

        self.parent_link.ensure = crash_once
        self.create_intake(session='dsh-6')
        status, _ = request(self.port, 'POST', '/api/v1/intakes/1/promote',
                            {'title': 't',
                             'parent_issue': {'owner': 'acme', 'repo': 'app', 'number': 187}})
        self.assertEqual(status, 500)
        with self.store.connection() as db:
            row = db.execute('SELECT phase,parent_state FROM dsh_promotions WHERE intake_id=1').fetchone()
        self.assertEqual(row['phase'], 'linking_parent')
        self.assertIsNone(row['parent_state'])
        status, second = request(self.port, 'POST', '/api/v1/intakes/1/promote',
                                 {'title': 't',
                                  'parent_issue': {'owner': 'acme', 'repo': 'app',
                                                   'number': 187}})
        self.assertEqual(status, 202)          # not proven linked -> stays 202
        self.assertEqual(self.parent_link.calls, [])  # never a second write
        self.assertIsNotNone(second['issue'])  # known child context preserved
        # When the remote turns out linked, the read-only verify settles it.
        self.parent_link.children['acme/app#187'].add(self.github.created[0]['issue'])
        status, result = request(self.port, 'POST', '/api/v1/intakes/1/promote',
                                 {'title': 't',
                                  'parent_issue': {'owner': 'acme', 'repo': 'app',
                                                   'number': 187}})
        self.assertEqual(status, 201)
        self.assertEqual(self.parent_link.calls, [])   # no write ever issued

    def test_create_uncertain_retry_uses_readonly_marker_lookup(self):
        self.github.fail_creates = 1
        self.create_intake(session='dsh-7')
        status, first = request(self.port, 'POST', '/api/v1/intakes/1/promote', {'title': 't'})
        self.assertEqual(status, 202)
        self.assertEqual(len(self.github.created), 0)  # never re-created blindly
        # While the create is unknown, the exact lookup sees the frozen intake.
        status, snapshot = request(self.port, 'GET',
                                   '/api/v1/tasks?intake_id=1&repo=acme/app')
        self.assertEqual([item['status'] for item in snapshot['intakes']], ['promoting'])
        # Simulate the remote create having landed: record the issue with the
        # exact durable marker, timestamped after the attempt began.
        with self.store.connection() as db:
            row = db.execute('SELECT marker,started_at FROM dsh_promotions WHERE intake_id=1').fetchone()
            marker, started = row['marker'], row['started_at']
        from datetime import datetime, timedelta, timezone
        later = (datetime.fromisoformat(started.replace('Z', '+00:00'))
                 + timedelta(seconds=1)).strftime('%Y-%m-%dT%H:%M:%SZ')
        self.github.created.append({
            'issue': 'acme/app#300', 'number': 300, 'request_id': marker,
            'body': f'接入请求：{marker}\n', 'created_at': later, 'state': 'open'})
        status, second = request(self.port, 'POST', '/api/v1/intakes/1/promote', {'title': 't'})
        self.assertEqual(status, 201)
        self.assertEqual(second['issue']['number'], 300)
        task = self.store.task(int(second['task']['local_id'][2:]))
        self.assertEqual(task['dsh_session_id'], 'dsh-7')
        self.assertEqual(task['state'], 'spec')
        self.assertEqual(len(self.github.created), 1)  # no second create

    def test_explicit_issue_reference_adopts_discovered_task(self):
        # Simulate a discovered DSH task for acme/app#777 (canonical issue).
        req = {'channel': 'dsh', 'bot': 'dsh', 'tenant': 'dsh', 'chat': 'dsh-discovered',
               'message': 'github:acme/app#777', 'sender': '', 'project': 'p',
               'text': 'GitHub Issue：acme/app#777', 'issue': 'acme/app#777',
               'repository': 'acme/app'}
        task, _ = self.store.begin(req)
        self.create_intake(session='dsh-8')
        status, result = request(self.port, 'POST', '/api/v1/intakes/1/promote',
                                 {'title': 'acme/app#777 登录问题'})
        self.assertEqual(status, 201)
        self.assertEqual(int(result['task']['local_id'][2:]), task['id'])
        adopted = self.store.task(task['id'])
        self.assertEqual(adopted['dsh_session_id'], 'dsh-8')
        self.assertEqual(len(self.github.created), 0)  # no second task/issue
        # another session cannot steal the adopted task
        self.create_intake(session='dsh-8b', repo='acme/app')
        status, err = request(self.port, 'POST', '/api/v1/intakes/2/promote',
                              {'title': 'acme/app#777 again'})
        self.assertEqual(status, 409)

    def test_issue_created_partial_retry_admits_single_task(self):
        self.create_intake(session='dsh-10')
        status, first = request(self.port, 'POST', '/api/v1/intakes/1/promote', {'title': 't'})
        self.assertEqual(status, 201)
        task_id = int(first['task']['local_id'][2:])
        # Simulate a crash after issue creation, before admission.
        with self.store.connection() as db:
            db.execute("UPDATE dsh_promotions SET phase='issue_created' WHERE intake_id=1")
            db.execute("UPDATE tasks SET state='creating' WHERE id=?", (task_id,))
            db.execute("UPDATE intakes SET state='ready' WHERE id=1")
        status, second = request(self.port, 'POST', '/api/v1/intakes/1/promote', {'title': 't'})
        self.assertEqual(status, 201)
        self.assertEqual(int(second['task']['local_id'][2:]), task_id)
        self.assertEqual(len(self.github.created), 1)
        self.assertEqual(self.store.task(task_id)['state'], 'spec')

    def test_concurrent_duplicate_promotion_converges(self):
        import threading
        self.create_intake(session='dsh-c')
        results = []

        def fire():
            results.append(request(self.port, 'POST', '/api/v1/intakes/1/promote',
                                   {'title': 't'}))

        threads = [threading.Thread(target=fire) for _ in range(2)]
        for thread in threads:
            thread.start()
        for thread in threads:
            thread.join()
        statuses = [status for status, _ in results]
        self.assertIn(201, statuses)
        self.assertTrue(all(status in (201, 202) for status in statuses))
        settled = {payload['task']['global_task_id']
                   for status, payload in results if status == 201}
        self.assertEqual(len(settled), 1)             # one canonical task
        self.assertEqual(len(self.github.created), 1)  # one Issue, no re-create

    def test_retry_discovery_never_writes_parent_and_reconciles_readonly(self):
        self.github.fail_creates = 1
        self.create_intake(session='dsh-r')
        status, first = request(self.port, 'POST', '/api/v1/intakes/1/promote',
                                {'title': 't',
                                 'parent_issue': {'owner': 'acme', 'repo': 'app',
                                                  'number': 187}})
        self.assertEqual(status, 202)
        self.assertEqual(self.parent_link.calls, [])  # no premature parent write
        # The remote issue landed; retry_discovery reconciles READ-ONLY via the
        # created-issue marker records (no local discoveries seeding needed):
        # it may settle the creation side but must not perform the parent
        # association.
        with self.store.connection() as db:
            row = db.execute('SELECT marker,started_at FROM dsh_promotions WHERE intake_id=1').fetchone()
        later = '2030-01-01T00:00:00Z'
        self.github.created.append({
            'issue': 'acme/app#400', 'number': 400, 'request_id': row['marker'],
            'body': f"接入请求：{row['marker']}\n", 'created_at': later, 'state': 'open'})
        task_id = int(first['task']['local_id'][2:])
        status, action = request(self.port, 'POST',
                                 f'/api/v1/tasks/{NODE}:t-{task_id}/actions/retry_discovery', {})
        self.assertEqual(status, 202)
        self.assertEqual(action.get('reconcile'), True)
        self.assertEqual(self.parent_link.calls, [])  # write-capable path untouched
        # Same-payload Promote settles the parent with the single intended write.
        status, result = request(self.port, 'POST', '/api/v1/intakes/1/promote',
                                 {'title': 't',
                                  'parent_issue': {'owner': 'acme', 'repo': 'app',
                                                   'number': 187}})
        self.assertEqual(status, 201)
        self.assertEqual(len(self.parent_link.calls), 1)

    def test_admission_requires_snapshot_and_watch_before_spec(self):
        self.watch.fail = True
        self.create_intake(session='dsh-w')
        status, first = request(self.port, 'POST', '/api/v1/intakes/1/promote', {'title': 't'})
        self.assertEqual(status, 202)  # watch failure keeps the task pending
        task_id = int(first['task']['local_id'][2:])
        self.assertEqual(self.store.task(task_id)['state'], 'creating')
        status, detail = request(self.port, 'GET', f'/api/v1/tasks/{NODE}:t-{task_id}')
        self.assertEqual(detail['status'], 'reconcile')  # WIP projected, never ready
        self.watch.fail = False
        status, second = request(self.port, 'POST', '/api/v1/intakes/1/promote', {'title': 't'})
        self.assertEqual(status, 201)
        task = self.store.task(task_id)
        self.assertEqual(task['state'], 'spec')
        self.assertEqual(self.watch.initialized, [(task_id, second['issue']['number'])])

    def test_assignee_node_rejects_remote_node(self):
        self.create_intake(session='dsh-n')
        status, err = request(self.port, 'POST', '/api/v1/intakes/1/promote',
                              {'title': 't', 'assignee_node': 'other-node'})
        self.assertEqual(status, 400)
        self.assertEqual(len(self.github.created), 0)  # refused before any effect

    def test_adopted_task_transcript_includes_session_messages(self):
        req = {'channel': 'dsh', 'bot': 'dsh', 'tenant': 'dsh', 'chat': 'dsh-disc2',
               'message': 'github:acme/app#778', 'sender': '', 'project': 'p',
               'text': 'GitHub Issue：acme/app#778', 'issue': 'acme/app#778',
               'repository': 'acme/app'}
        task, _ = self.store.begin(req)
        self.create_intake(session='dsh-t')
        request(self.port, 'POST', '/api/v1/intakes/1/messages',
                {'author': 'alice', 'text': '会话内补充：优先 OAuth'})
        status, result = request(self.port, 'POST', '/api/v1/intakes/1/promote',
                                 {'title': 'acme/app#778 登录'})
        self.assertEqual(status, 201)
        self.assertEqual(int(result['task']['local_id'][2:]), task['id'])
        # only one canonical task: the placeholder-free adoption
        with self.store.connection() as db:
            count = db.execute("SELECT count(*) AS n FROM tasks WHERE lower(issue)='acme/app#778'").fetchone()['n']
        self.assertEqual(count, 1)
        transcript = self.store.transcript(task['id'])
        self.assertIn('优先 OAuth', transcript)  # adoption transcript by intake.task_id

    # -- exact intake_id ownership lookup ---------------------------------------

    def test_exact_lookup_pending_settled_and_closed(self):
        self.create_intake(session='dsh-l1')
        # Pending (collecting): exact lookup finds it with the real status.
        status, snapshot = request(self.port, 'GET',
                                   '/api/v1/tasks?intake_id=1&repo=acme/app')
        self.assertEqual(status, 200)
        self.assertEqual(len(snapshot['intakes']), 1)
        self.assertEqual(snapshot['intakes'][0]['id'], '1')
        self.assertEqual(snapshot['intakes'][0]['status'], 'collecting')
        self.assertEqual(snapshot['intakes'][0]['dsh_session_id'], 'dsh-l1')
        # tasks/attention are unchanged by the narrow lookup.
        status, plain = request(self.port, 'GET', '/api/v1/tasks?repo=acme/app')
        self.assertEqual(plain['tasks'], snapshot['tasks'])
        self.assertEqual(plain['attention'], snapshot['attention'])
        # Settled: historical final record via explicit lookup only.
        status, result = request(self.port, 'POST', '/api/v1/intakes/1/promote', {'title': 't'})
        self.assertEqual(status, 201)
        status, snapshot = request(self.port, 'GET',
                                   '/api/v1/tasks?intake_id=1&repo=acme/app')
        self.assertEqual([item['status'] for item in snapshot['intakes']], ['promoted'])
        # Default list never shows frozen/final intakes.
        status, plain = request(self.port, 'GET', '/api/v1/tasks?repo=acme/app')
        self.assertEqual(plain['intakes'], [])
        # Closed: cancelled intake found explicitly, marked closed.
        self.create_intake(session='dsh-l2')
        with self.store.connection() as db:
            db.execute("UPDATE intakes SET state='cancelled' WHERE id=2")
        status, snapshot = request(self.port, 'GET',
                                   '/api/v1/tasks?intake_id=2&repo=acme/app')
        self.assertEqual([item['status'] for item in snapshot['intakes']], ['closed'])

    def test_exact_lookup_repo_mismatch_and_invalid_input(self):
        self.create_intake(session='dsh-l3')
        # Repo filter is authoritative: a different canonical repo never leaks.
        status, snapshot = request(self.port, 'GET',
                                   '/api/v1/tasks?intake_id=1&repo=acme/other')
        self.assertEqual(status, 200)
        self.assertEqual(snapshot['intakes'], [])
        # Unknown id: empty, still 200 (narrow lookup, no leak either way).
        status, snapshot = request(self.port, 'GET',
                                   '/api/v1/tasks?intake_id=99&repo=acme/app')
        self.assertEqual(status, 200)
        self.assertEqual(snapshot['intakes'], [])
        # Malformed values are rejected outright (blank is parsed as absent).
        for bad in ('0', '-1', '1.5', 'abc', '%D9%A1', '9223372036854775808', '9' * 19):
            status, err = request(self.port, 'GET', f'/api/v1/tasks?intake_id={bad}')
            self.assertEqual(status, 400, bad)
        # 19-digit SQLite INTEGER maximum is a valid exact lookup (no such id).
        status, snapshot = request(
            self.port, 'GET', '/api/v1/tasks?intake_id=9223372036854775807&repo=acme/app')
        self.assertEqual(status, 200)
        self.assertEqual(snapshot['intakes'], [])
        # The exact lookup narrowly serves repo ownership: repo is required.
        status, err = request(self.port, 'GET', '/api/v1/tasks?intake_id=1')
        self.assertEqual(status, 400)

    def test_promote_refused_on_cancelled_intake_without_attempt(self):
        self.create_intake(session='dsh-z')
        with self.store.connection() as db:
            db.execute("UPDATE intakes SET state='cancelled' WHERE id=1")
        status, err = request(self.port, 'POST', '/api/v1/intakes/1/promote', {'title': 't'})
        self.assertEqual(status, 409)
        self.assertEqual(err['error']['code'], 'invalid_state')
        self.assertEqual(len(self.github.created), 0)  # no effect

    # -- startup recovery keeps DSH frozen, preserves Feishu recovery -----------

    def test_startup_recovery_keeps_dsh_frozen_and_restores_legacy_rows(self):
        from pipeline.intake import IntakeStore
        self.github.fail_creates = 1
        self.create_intake(session='dsh-x')
        status, first = request(self.port, 'POST', '/api/v1/intakes/1/promote', {'title': 't'})
        self.assertEqual(status, 202)
        # Same-key append on the frozen intake is refused (also after any
        # startup recovery, see below).
        status, err = request(self.port, 'POST', '/api/v1/intakes/1/messages',
                              {'author': 'a', 'text': 'late'})
        self.assertEqual(status, 409)
        # Simulate an old rollout having rewritten the frozen DSH row via the
        # legacy recovery, then run the ACTUAL production startup recovery and
        # restart the API on the same persisted database.
        with self.store.connection() as db:
            db.execute("UPDATE intakes SET state='promotion_unknown' WHERE id=1")
        IntakeStore(self.store.path).recover_promotions()
        self.server.shutdown()
        self._start()  # DSH migration restores the unfinished attempt's freeze
        with self.store.connection() as db:
            row = db.execute('SELECT state FROM intakes WHERE id=1').fetchone()
        self.assertEqual(row['state'], 'promoting')
        # The intake stays frozen before and after startup.
        status, err = request(self.port, 'POST', '/api/v1/intakes/1/messages',
                              {'author': 'a', 'text': 'still frozen'})
        self.assertEqual(status, 409)
        # Same-key Promote still drives the durable attempt to settlement.
        with self.store.connection() as db:
            promo = db.execute('SELECT marker,started_at FROM dsh_promotions WHERE intake_id=1').fetchone()
        from datetime import datetime, timedelta, timezone
        later = (datetime.fromisoformat(promo['started_at'].replace('Z', '+00:00'))
                 + timedelta(seconds=1)).strftime('%Y-%m-%dT%H:%M:%SZ')
        self.github.created.append({
            'issue': 'acme/app#500', 'number': 500, 'request_id': promo['marker'],
            'body': f"接入请求：{promo['marker']}\n", 'created_at': later, 'state': 'open'})
        status, result = request(self.port, 'POST', '/api/v1/intakes/1/promote', {'title': 't'})
        self.assertEqual(status, 201)
        self.assertEqual(result['issue']['number'], 500)
        # Inherited Feishu recovery is preserved: a promoting Feishu intake is
        # rewritten to promotion_unknown by the same production call.
        with self.store.connection() as db:
            db.execute('''INSERT INTO intakes(channel,bot,tenant,chat,request_message,requester,
                          project,request_text,last_input)
                          VALUES('feishu','b','t','c','m','u','p','x',0)''')
            db.execute("UPDATE intakes SET state='promoting' WHERE channel='feishu'")
        IntakeStore(self.store.path).recover_promotions()
        with self.store.connection() as db:
            row = db.execute("SELECT state FROM intakes WHERE channel='feishu'").fetchone()
        self.assertEqual(row['state'], 'promotion_unknown')


if __name__ == '__main__':
    unittest.main()
