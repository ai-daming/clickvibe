import { asApiFailure, redactSecrets, toSingleLine } from '@/lib/api-error'
import {
  lookupMaterialOperation,
  lookupSessionMaterialOperation,
  MATERIAL_UPLOAD_TIMEOUT_MS,
  type MaterialView,
  uploadSessionMaterial,
  uploadStandaloneMaterial,
} from './intake-api'

export { MATERIAL_UPLOAD_TIMEOUT_MS }

export type MaterialUploadTarget =
  | { kind: 'draft'; repo: string; createKey: string }
  | { kind: 'session'; sessionId: string }

export interface MaterialUploadFile {
  operationId: string
  name: string
  contentType: string
  data: Uint8Array
}

export function materialUploadTargetKey(target: MaterialUploadTarget): string {
  return target.kind === 'draft' ? `draft:${target.createKey}:${target.repo}` : `session:${target.sessionId}`
}

export function describeMaterialState(state: string): string {
  switch (state) {
    case 'parsing':
      return '解析中'
    case 'ready':
      return '已就绪'
    case 'fragment':
      return '待补齐片段'
    case 'partial':
      return '部分失败，可更正'
    default:
      return '已接收'
  }
}

async function lookupReceived(
  target: MaterialUploadTarget,
  file: Pick<MaterialUploadFile, 'operationId'>,
  signal?: AbortSignal,
): Promise<MaterialView | null> {
  const extra = signal ? { signal } : {}
  return target.kind === 'session'
    ? lookupSessionMaterialOperation({ sessionId: target.sessionId, operationId: file.operationId, ...extra })
    : lookupMaterialOperation({
        repo: target.repo,
        createKey: target.createKey,
        operationId: file.operationId,
        ...extra,
      })
}

async function uploadOnce(target: MaterialUploadTarget, file: MaterialUploadFile): Promise<MaterialView> {
  return target.kind === 'session'
    ? uploadSessionMaterial({
        sessionId: target.sessionId,
        operationId: file.operationId,
        name: file.name,
        contentType: file.contentType,
        data: file.data,
      })
    : uploadStandaloneMaterial({
        repo: target.repo,
        createKey: target.createKey,
        operationId: file.operationId,
        name: file.name,
        contentType: file.contentType,
        data: file.data,
      })
}

export async function resumeMaterialUpload(
  target: MaterialUploadTarget,
  file: MaterialUploadFile,
): Promise<MaterialView> {
  const received = await lookupReceived(target, file)
  if (received) return received
  try {
    return await uploadOnce(target, file)
  } catch (cause) {
    const failure = asApiFailure(cause)
    const conflicted = failure.kind === 'server' && failure.status === 409
    if (!conflicted) throw cause
    const replayed = await lookupReceived(target, file)
    if (replayed) return replayed
    throw {
      ...failure,
      message: toSingleLine(
        redactSecrets(failure.message || '上传结果未确认：同一编号的内容不一致，请移除该文件后重新添加'),
      ),
    }
  }
}

export type MaterialProbeResult =
  | { fileId: string; status: 'received'; material: MaterialView }
  | { fileId: string; status: 'missing' }
  | { fileId: string; status: 'failed'; message: string }

export interface MaterialProbeFile {
  fileId: string
  operationId: string
}

export async function probeMaterialUpload(
  target: MaterialUploadTarget,
  file: MaterialProbeFile,
  signal?: AbortSignal,
): Promise<MaterialProbeResult> {
  try {
    const material = await lookupReceived(target, file, signal)
    if (material) return { fileId: file.fileId, status: 'received', material }
    return { fileId: file.fileId, status: 'missing' }
  } catch (cause: unknown) {
    const failure = asApiFailure(cause)
    const detail = failure.kind === 'network' ? failure.cause : failure.message || `HTTP ${failure.status ?? ''}`
    return { fileId: file.fileId, status: 'failed', message: toSingleLine(redactSecrets(detail)).slice(0, 200) }
  }
}

export async function probeRestoredMaterials(
  target: MaterialUploadTarget,
  files: MaterialProbeFile[],
  signal?: AbortSignal,
): Promise<MaterialProbeResult[]> {
  const results: MaterialProbeResult[] = []
  for (const file of files) {
    if (signal?.aborted) break
    results.push(await probeMaterialUpload(target, file, signal))
  }
  return results
}
