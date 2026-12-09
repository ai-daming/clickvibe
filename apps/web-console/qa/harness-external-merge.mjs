import { FIXTURE_PASSWORD, FIXTURE_USERNAME } from './auth-helpers.mjs'
import { EXTERNAL_MERGE_TASK_ID } from './external-merge-fixture.mjs'

const openTask = document.querySelector('#open-task')
openTask.addEventListener('click', async () => {
  openTask.disabled = true
  const login = await fetch('/api/v1/auth/login', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ username: FIXTURE_USERNAME, password: FIXTURE_PASSWORD }),
  })
  if (!login.ok) throw new Error('Fixture authentication failed')
  await login.text()
  location.replace('/tasks/' + EXTERNAL_MERGE_TASK_ID)
})
