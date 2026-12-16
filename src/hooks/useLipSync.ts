'use client';

import { useEffect, useRef, useState } from 'react';
import { LIPSYNC, ZERO_VOWEL_WEIGHTS, type VowelWeights } from '@/lib/vrm/constants';

interface UseLipSyncResult {
  mouthValueRef: React.RefObject<number>;
  vowelWeightsRef: React.RefObject<VowelWeights>;
  level: number;
  isReady: boolean;
  error: string | null;
}

function bandEnergy(
  freq: Uint8Array,
  binHz: number,
  minHz: number,
  maxHz: number,
): number {
  const start = Math.max(1, Math.floor(minHz / binHz));
  const end = Math.min(freq.length - 1, Math.ceil(maxHz / binHz));
  if (end <= start) return 0;
  let sum = 0;
  for (let i = start; i <= end; i++) {
    sum += freq[i] / 255;
  }
  return sum / (end - start + 1);
}

// Estimate normalized vowel ratios (summing to 1) from vocal formant bands
// so mouth movement articulates across aa/ih/ou/ee/oh instead of only jaw-open.
function estimateVowelRatios(freq: Uint8Array, binHz: number): VowelWeights {
  const low = bandEnergy(freq, binHz, 130, 420);
  const mid1 = bandEnergy(freq, binHz, 420, 950);
  const mid2 = bandEnergy(freq, binHz, 950, 2000);
  const high = bandEnergy(freq, binHz, 2000, 3800);

  const total = low + mid1 + mid2 + high;
  if (total < 0.02) {
    return { aa: 0.65, oh: 0.25, ou: 0.05, ee: 0.05, ih: 0 };
  }

  const l = low / total;
  const m1 = mid1 / total;
  const m2 = mid2 / total;
  const h = high / total;

  const rawAa = Math.pow(Math.max(0, m1 * 1.15 + m2 * 0.45), 1.4);
  const rawOh = Math.pow(Math.max(0, Math.min(l, m1) * 1.4 + l * 0.35 + m1 * 0.25), 1.4);
  const rawOu = Math.pow(Math.max(0, (l - m1 * 0.55) * 1.35 + l * 0.25), 1.4);
  const rawEe = Math.pow(Math.max(0, m2 * 0.85 + h * 0.65), 1.4);
  const rawIh = Math.pow(Math.max(0, h * 1.15 + Math.max(0, h - m1 * 0.5) * 0.4), 1.4);

  const sum = rawAa + rawOh + rawOu + rawEe + rawIh;
  if (sum <= 1e-5) {
    return { aa: 0.65, oh: 0.25, ou: 0.05, ee: 0.05, ih: 0 };
  }

  return {
    aa: rawAa / sum,
    ih: rawIh / sum,
    ou: rawOu / sum,
    ee: rawEe / sum,
    oh: rawOh / sum,
  };
}

// Microphone amplitude + formant analysis -> mouth-open & vowel weights (0..1).
export function useLipSync(
  enabled: boolean,
  micVolume: number = LIPSYNC.DEFAULT_MIC_VOLUME,
): UseLipSyncResult {
  const mouthValueRef = useRef(0);
  const vowelWeightsRef = useRef<VowelWeights>({ ...ZERO_VOWEL_WEIGHTS });
  const vowelRatioRef = useRef<VowelWeights>({ aa: 0.65, oh: 0.25, ou: 0.05, ee: 0.05, ih: 0 });
  const volumeRef = useRef(micVolume);
  const [level, setLevel] = useState(0);
  const [isReady, setIsReady] = useState(false);
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    volumeRef.current = micVolume;
  }, [micVolume]);

  useEffect(() => {
    if (!enabled) {
      mouthValueRef.current = 0;
      vowelWeightsRef.current = { ...ZERO_VOWEL_WEIGHTS };
      return;
    }

    let audioCtx: AudioContext | null = null;
    let analyser: AnalyserNode | null = null;
    let source: MediaStreamAudioSourceNode | null = null;
    let stream: MediaStream | null = null;
    let rafId: number | null = null;
    let lastUiUpdate = 0;
    let lastTick = 0;
    let cancelled = false;

    async function setup() {
      try {
        stream = await navigator.mediaDevices.getUserMedia({
          audio: { echoCancellation: true, noiseSuppression: true, autoGainControl: false },
        });
        if (cancelled) return;

        audioCtx = new (window.AudioContext || (window as any).webkitAudioContext)();
        source = audioCtx.createMediaStreamSource(stream);
        analyser = audioCtx.createAnalyser();
        analyser.fftSize = 1024;
        analyser.smoothingTimeConstant = 0.5;
        source.connect(analyser);

        const timeBuffer = new Uint8Array(analyser.fftSize);
        const freqBuffer = new Uint8Array(analyser.frequencyBinCount);
        const binHz = audioCtx.sampleRate / analyser.fftSize;
        lastTick = performance.now();

        const tick = () => {
          if (!analyser || cancelled) return;
          const now = performance.now();
          const dt = Math.min((now - lastTick) / 1000, 0.1);
          lastTick = now;

          analyser.getByteTimeDomainData(timeBuffer);
          let sum = 0;
          for (let i = 0; i < timeBuffer.length; i++) {
            const v = (timeBuffer[i] - 128) / 128;
            sum += v * v;
          }
          const rms = Math.sqrt(sum / timeBuffer.length);
          const db = 20 * Math.log10(Math.max(rms, 1e-6));

          let targetOpen = 0;
          if (db > LIPSYNC.DB_MIN) {
            const norm = Math.min(1, (db - LIPSYNC.DB_MIN) / (LIPSYNC.DB_MAX - LIPSYNC.DB_MIN));
            const shaped = Math.pow(norm, LIPSYNC.RESPONSE_EXPONENT);
            targetOpen = Math.min(1, shaped * volumeRef.current);
          }

          // Fast attack on syllable onset, smooth release so mouth closes naturally.
          const prev = mouthValueRef.current;
          const speed = targetOpen > prev ? LIPSYNC.ATTACK_SPEED : LIPSYNC.RELEASE_SPEED;
          let nextOpen = prev + (targetOpen - prev) * Math.min(1, dt * speed);
          if (nextOpen < 0.004 && targetOpen === 0) nextOpen = 0;
          mouthValueRef.current = nextOpen;

          // Only update vowel ratios when speech energy is present; hold last shape during release.
          if (targetOpen > 0.03) {
            analyser.getByteFrequencyData(freqBuffer);
            const targetRatios = estimateVowelRatios(freqBuffer, binHz);
            const k = Math.min(1, dt * LIPSYNC.VOWEL_LERP_SPEED);
            const cur = vowelRatioRef.current;
            cur.aa += (targetRatios.aa - cur.aa) * k;
            cur.ih += (targetRatios.ih - cur.ih) * k;
            cur.ou += (targetRatios.ou - cur.ou) * k;
            cur.ee += (targetRatios.ee - cur.ee) * k;
            cur.oh += (targetRatios.oh - cur.oh) * k;
          }

          const r = vowelRatioRef.current;
          const w = vowelWeightsRef.current;
          w.aa = r.aa * nextOpen;
          w.ih = r.ih * nextOpen;
          w.ou = r.ou * nextOpen;
          w.ee = r.ee * nextOpen;
          w.oh = r.oh * nextOpen;

          if (now - lastUiUpdate > 80) {
            lastUiUpdate = now;
            setLevel(nextOpen);
          }
          rafId = requestAnimationFrame(tick);
        };
        tick();
        setIsReady(true);
      } catch (err: any) {
        if (cancelled) return;
        const msg = err?.name === 'NotAllowedError'
          ? 'Microphone permission denied'
          : err?.message || 'Could not access microphone';
        setError(msg);
        setIsReady(false);
      }
    }
    setup();

    return () => {
      cancelled = true;
      if (rafId) cancelAnimationFrame(rafId);
      source?.disconnect();
      analyser?.disconnect();
      audioCtx?.close();
      stream?.getTracks().forEach((t) => t.stop());
      mouthValueRef.current = 0;
      vowelWeightsRef.current = { ...ZERO_VOWEL_WEIGHTS };
      setLevel(0);
      setIsReady(false);
    };
  }, [enabled]);

  return { mouthValueRef, vowelWeightsRef, level, isReady, error };
}
