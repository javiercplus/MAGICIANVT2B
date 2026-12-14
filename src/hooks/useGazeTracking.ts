'use client';

import { useEffect, useRef } from 'react';
import { computeGazeTarget } from '@/lib/vrm/gazeMath';
import type { GazeTarget } from '@/lib/vrm/constants';

interface ElectronCursorPos {
  x: number;
  y: number;
  windowFocused?: boolean;
}

interface ElectronCursorAPI {
  getGlobalCursor?: () => Promise<ElectronCursorPos | null>;
  setGlobalTracking?: (enabled: boolean) => void;
  syncGlobalCursor?: (x: number, y: number) => void;
  onGlobalCursor?: (callback: (pos: ElectronCursorPos | null) => void) => () => void;
}

interface UseGazeTrackingOptions {
  enabled: boolean;
  globalTracking?: boolean;
}

export function useGazeTracking(options: UseGazeTrackingOptions) {
  const { enabled, globalTracking = false } = options;
  const desiredRef = useRef<GazeTarget>({ x: 0, y: 0 });
  const currentRef = useRef<GazeTarget>({ x: 0, y: 0 });
  const hasMouseRef = useRef(false);
  const inWindowRef = useRef(false);

  useEffect(() => {
    const electronApi = (window as unknown as { electronAPI?: ElectronCursorAPI }).electronAPI;
    const canPush = !!(electronApi?.setGlobalTracking && electronApi?.onGlobalCursor);
    const canPoll = !!electronApi?.getGlobalCursor;
    const useGlobal = globalTracking && (canPush || canPoll);

    const updateFromAbsolute = (clientX: number, clientY: number) => {
      desiredRef.current = computeGazeTarget(
        clientX, clientY, window.innerWidth, window.innerHeight
      );
    };

    const onMouseEnter = (e: MouseEvent) => {
      if (!enabled) return;
      inWindowRef.current = true;
      hasMouseRef.current = true;
      updateFromAbsolute(e.clientX, e.clientY);
      if (useGlobal) {
        electronApi?.syncGlobalCursor?.(e.clientX, e.clientY);
      }
    };

    const onMouseMove = (e: MouseEvent) => {
      if (!enabled) return;
      inWindowRef.current = true;
      hasMouseRef.current = true;
      updateFromAbsolute(e.clientX, e.clientY);
      if (useGlobal) {
        electronApi?.syncGlobalCursor?.(e.clientX, e.clientY);
      }
    };

    const resetToForward = () => { desiredRef.current = { x: 0, y: 0 }; };
    const onMouseLeave = (e: MouseEvent) => {
      inWindowRef.current = false;
      if (!enabled) return;
      if (useGlobal) {
        electronApi?.syncGlobalCursor?.(e.clientX, e.clientY);
        return;
      }
      hasMouseRef.current = false;
      resetToForward();
    };
    const onBlur = () => {
      inWindowRef.current = false;
      if (!enabled || useGlobal) return;
      hasMouseRef.current = false;
      resetToForward();
    };

    document.addEventListener('mouseenter', onMouseEnter);
    window.addEventListener('mousemove', onMouseMove);
    document.addEventListener('mouseleave', onMouseLeave);
    window.addEventListener('blur', onBlur);

    const applyGlobal = (pos: ElectronCursorPos | null) => {
      if (!pos) return;
      // While the pointer is inside the window, DOM mousemove is 100% pixel-exact
      // and avoids any IPC/evdev drift.
      if (inWindowRef.current) return;
      hasMouseRef.current = true;
      updateFromAbsolute(pos.x, pos.y);
    };

    let rafId = 0;
    let cancelled = false;
    let unsubscribe: (() => void) | null = null;

    if (enabled && useGlobal && canPush && electronApi?.setGlobalTracking && electronApi?.onGlobalCursor) {
      unsubscribe = electronApi.onGlobalCursor(applyGlobal);
      electronApi.setGlobalTracking(true);
    } else if (enabled && useGlobal && canPoll && electronApi?.getGlobalCursor) {
      const getGlobalCursor = electronApi.getGlobalCursor;
      const pollGlobal = async () => {
        if (cancelled) return;
        try {
          applyGlobal(await getGlobalCursor());
        } catch {
          // ignore transient IPC errors
        }
        if (!cancelled) rafId = requestAnimationFrame(pollGlobal);
      };
      rafId = requestAnimationFrame(pollGlobal);
    }

    if (!enabled) resetToForward();

    return () => {
      cancelled = true;
      cancelAnimationFrame(rafId);
      unsubscribe?.();
      if (canPush) electronApi?.setGlobalTracking?.(false);
      document.removeEventListener('mouseenter', onMouseEnter);
      window.removeEventListener('mousemove', onMouseMove);
      document.removeEventListener('mouseleave', onMouseLeave);
      window.removeEventListener('blur', onBlur);
      hasMouseRef.current = false;
      inWindowRef.current = false;
    };
  }, [enabled, globalTracking]);

  return { desiredRef, currentRef, hasMouseRef };
}
