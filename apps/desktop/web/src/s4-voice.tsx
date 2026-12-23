import { useLayoutEffect, useRef, useState } from 'react'
import type { S4Bridge } from '@evernet/shared-ts'
import type { MessagingSession } from './s3-session'
import { Button } from './ui'

const sampleRate = 16000
const maxSamples = 60 * sampleRate

export type ComposerProps = {
  session: MessagingSession
  roomId: string
  operationId(): string
  canSend(): boolean
  disabled: boolean
}

function pcmBytes(input: Float32Array) {
  const data = new Uint8Array(input.length * 2)
  const view = new DataView(data.buffer)
  for (let i = 0; i < input.length; i++) {
    const value = Math.round(input[i] * 32768)
    view.setInt16(i * 2, Math.max(-32768, Math.min(32767, value)), true)
  }
  input.fill(0)
  return data
}

export function VoiceRecorder({ session, roomId, operationId, canSend, disabled }: ComposerProps) {
  const active = useRef<{ cancel(): void; finish(): void } | null>(null)
  const [phase, setPhase] = useState<'idle' | 'starting' | 'recording' | 'sending'>('idle')
  const [seconds, setSeconds] = useState(0)
  const [error, setError] = useState('')
  useLayoutEffect(() => {
    const cancel = () => active.current?.cancel()
    window.addEventListener('pagehide', cancel)
    return () => {
      window.removeEventListener('pagehide', cancel)
      cancel()
    }
  }, [session, roomId, disabled])

  async function start() {
    if (active.current || disabled || !canSend()) return
    const bridge = session.bridge as S4Bridge
    const session_generation = session.generation
    let context: AudioContext | undefined
    let stream: MediaStream | undefined
    let processor: ScriptProcessorNode | undefined
    let recording_id = ''
    let samples = 0
    let sequence = 0
    const queued = new Set<Uint8Array>()
    let pending = Promise.resolve()
    let timer: number | undefined
    let stopped = false
    let cancelled = false
    const current = { cancel: () => cancel(), finish: () => void finish() }
    active.current = current
    setPhase('starting')
    setSeconds(0)
    setError('')

    function stop() {
      stopped = true
      window.clearTimeout(timer)
      if (processor) {
        processor.onaudioprocess = null
        processor.disconnect()
      }
      stream?.getTracks().forEach(track => track.stop())
      if (context) void context.close().catch(() => console.warn('麦克风音频上下文关闭失败。'))
      context = undefined
    }

    async function discard() {
      if (!recording_id) return
      try {
        const reply = await bridge.cancelAudioRecording({ session_generation, recording_id })
        if (!reply.ok && reply.reason !== 'stale_session') console.warn('取消录音未确认。')
      } catch {
        console.warn('取消录音请求失败。')
      }
    }

    function cancel(message = '') {
      if (active.current !== current) return
      cancelled = true
      stop()
      for (const frame of queued) frame.fill(0)
      queued.clear()
      void discard()
      active.current = null
      setPhase('idle')
      setError(message)
    }

    function failed() {
      cancel('语音录制或发送失败，请重试。')
    }

    async function finish() {
      if (stopped) return
      stop()
      setPhase('sending')
      try {
        await pending
        if (cancelled) return
        if (samples < 16 || !canSend()) return failed()
        const result = await bridge.finishAudioRecordingAndSend({ session_generation, recording_id,
          operation_id: operationId(), duration_ms: Math.floor(samples * 1000 / sampleRate) })
        if (cancelled) return
        session.refresh()
        if (!result.ok || result.value.state === 'failed') return failed()
        active.current = null
        setPhase('idle')
      } catch {
        failed()
      }
    }

    try {
      context = new AudioContext({ sampleRate })
      const resumed = context.resume()
      void resumed.catch(failed)
      stream = await navigator.mediaDevices.getUserMedia({ audio: { channelCount: 1 }, video: false })
      if (cancelled) return stop()
      const track = stream.getAudioTracks()[0]
      if (!track || track.readyState !== 'live') throw new Error()
      track.addEventListener('ended', failed, { once: true })
      await resumed
      if (cancelled) return
      const result = await bridge.beginAudioRecording({ session_generation, room_id: roomId, mime_type: 'audio/wav' })
      if (!result.ok) return failed()
      recording_id = result.value.recording_id
      if (cancelled) return discard()
      if (!canSend()) return cancel()
      const source = context.createMediaStreamSource(stream)
      // Web Audio resamples the microphone to the context rate. The output
      // stays silent. Each callback carries at most 4096 bytes of PCM.
      processor = context.createScriptProcessor(2048, 1, 1)
      processor.onaudioprocess = ({ inputBuffer }) => {
        if (stopped) return
        // Only encode the frame being handed to IPC. Retain at most 64 KiB
        // of writable PCM during backpressure so cancel can wipe it immediately.
        if (queued.size >= 16) return failed()
        const input = inputBuffer.getChannelData(0)
        const frame = pcmBytes(input.subarray(0, maxSamples - samples))
        queued.add(frame)
        samples += frame.length / 2
        setSeconds(Math.floor(samples / sampleRate))
        pending = pending.then(async () => {
          if (cancelled) return
          const chunk_base64 = btoa(String.fromCharCode(...frame))
          frame.fill(0)
          queued.delete(frame)
          const reply = await bridge.appendAudioRecordingChunk({ session_generation, recording_id,
            sequence: sequence++, chunk_base64 })
          if (!reply.ok) failed()
        }).catch(failed)
        if (samples === maxSamples) void finish()
      }
      source.connect(processor)
      processor.connect(context.destination)
      setPhase('recording')
      timer = window.setTimeout(() => void finish(), 60000)
    } catch {
      cancel('麦克风不可用，请检查设备和录音权限。')
    }
  }

  return <>
    {phase === 'idle' && <Button variant="ghost" disabled={disabled} onClick={() => void start()}>语音</Button>}
    {phase === 'starting' && <span role="status">正在连接麦克风…</span>}
    {phase === 'recording' && <>
      <span role="timer">0:{String(seconds).padStart(2, '0')} / 1:00</span>
      <Button onClick={() => active.current?.finish()}>停止并发送</Button>
    </>}
    {(phase === 'starting' || phase === 'recording') &&
      <Button variant="ghost" onClick={() => active.current?.cancel()}>取消录音</Button>}
    {phase === 'sending' && <span role="status">正在发送语音…</span>}
    {error && <p role="alert" className="field-error">{error}</p>}
  </>
}
