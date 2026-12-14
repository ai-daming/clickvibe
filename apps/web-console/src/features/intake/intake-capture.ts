export function captureTimestamp(): string {
  const now = new Date()
  const pad = (value: number) => String(value).padStart(2, '0')
  return `${now.getFullYear()}${pad(now.getMonth() + 1)}${pad(now.getDate())}-${pad(now.getHours())}${pad(now.getMinutes())}${pad(now.getSeconds())}`
}

export function recordingSupported(): boolean {
  return (
    typeof window !== 'undefined' && typeof window.MediaRecorder === 'function' && navigator.mediaDevices !== undefined
  )
}

export function stopRecording(recorder: { state: string; stop: () => void } | null | undefined): void {
  if (!recorder) return
  if (recorder.state !== 'inactive') recorder.stop()
}

function releaseStream(stream: MediaStream | null): void {
  stream?.getTracks().forEach((track) => {
    track.stop()
  })
}

async function pickMimeType(preferred: string): Promise<string> {
  if (typeof MediaRecorder === 'function' && MediaRecorder.isTypeSupported(preferred)) return preferred
  return ''
}

export async function startStreamRecording(
  stream: MediaStream,
  preferredMimeType: string,
  fileName: string,
  onFile: (file: File | null) => void,
): Promise<MediaRecorder> {
  const mimeType = await pickMimeType(preferredMimeType)
  const recorder = mimeType === '' ? new MediaRecorder(stream) : new MediaRecorder(stream, { mimeType })
  const chunks: Blob[] = []
  recorder.addEventListener('dataavailable', (event) => {
    if (event.data.size > 0) chunks.push(event.data)
  })
  recorder.addEventListener('stop', () => {
    stream.getTracks().forEach((track) => {
      track.stop()
    })
    if (chunks.length === 0) {
      onFile(null)
      return
    }
    const type = chunks[0]?.type || mimeType || 'application/octet-stream'
    onFile(new File(chunks, fileName, { type }))
  })
  recorder.start(1000)
  return recorder
}

export async function startAudioRecording(onFile: (file: File | null) => void): Promise<MediaRecorder> {
  const stream = await navigator.mediaDevices.getUserMedia({ audio: true })
  try {
    return await startStreamRecording(stream, 'audio/webm;codecs=opus', `录音-${captureTimestamp()}.webm`, onFile)
  } catch (cause) {
    releaseStream(stream)
    throw cause
  }
}

export async function startScreenRecording(onFile: (file: File | null) => void): Promise<MediaRecorder> {
  const stream = await navigator.mediaDevices.getDisplayMedia({
    video: true,
    audio: true,
  })
  try {
    const recorder = await startStreamRecording(
      stream,
      'video/webm;codecs=vp9',
      `屏幕录制-${captureTimestamp()}.webm`,
      onFile,
    )
    const screenTrack = stream.getVideoTracks()[0]
    screenTrack?.addEventListener('ended', () => {
      if (recorder.state !== 'inactive') recorder.stop()
    })
    return recorder
  } catch (cause) {
    releaseStream(stream)
    throw cause
  }
}
