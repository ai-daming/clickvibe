import { describe, expect, it, vi } from 'vitest'
import { startStreamRecording, stopRecording } from './intake-capture'

function fakeRecorder(state: string) {
  return { state, stop: vi.fn() }
}

describe('recording teardown', () => {
  it('stops an active recorder so its stop listener releases the tracks', () => {
    const recorder = fakeRecorder('recording')
    stopRecording(recorder)
    expect(recorder.stop).toHaveBeenCalledTimes(1)
  })

  it('leaves an already inactive recorder alone', () => {
    const recorder = fakeRecorder('inactive')
    stopRecording(recorder)
    expect(recorder.stop).not.toHaveBeenCalled()
  })

  it('tolerates a missing recorder', () => {
    expect(() => stopRecording(null)).not.toThrow()
    expect(() => stopRecording(undefined)).not.toThrow()
  })

  it('releases a stop with no recorded data and reports it instead of hanging', async () => {
    class FakeRecorder {
      static isTypeSupported() {
        return false
      }
      state = 'recording'
      chunks: Blob[] = []
      listeners = new Map<string, Array<(event: unknown) => void>>()
      addEventListener(name: string, listener: (event: unknown) => void) {
        this.listeners.set(name, [...(this.listeners.get(name) ?? []), listener])
      }
      start() {}
      stop() {
        this.state = 'inactive'
        for (const listener of this.listeners.get('stop') ?? []) listener({ data: new Blob() })
      }
    }
    vi.stubGlobal('MediaRecorder', FakeRecorder)
    const onFile = vi.fn()
    const trackStop = vi.fn()
    const tracks = [{ stop: trackStop }]
    const stream = {
      getTracks: () => tracks,
    } as unknown as MediaStream
    const recorder = await startStreamRecording(stream, '', 'x.webm', onFile)
    recorder.stop()
    await new Promise((resolve) => setTimeout(resolve, 0))
    expect(onFile).toHaveBeenCalledWith(null)
    expect(trackStop).toHaveBeenCalled()
    vi.unstubAllGlobals()
  })
})
