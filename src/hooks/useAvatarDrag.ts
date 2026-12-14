'use client';

import { useCallback, useEffect, useRef } from 'react';
import * as THREE from 'three';
import { CAMERA, DEFAULT_MODEL_ROTATION, DRAG, type ModelRotation } from '@/lib/vrm/constants';

interface UseAvatarDragResult {
  offsetRef: React.RefObject<THREE.Vector3>;
  rotationRef: React.RefObject<ModelRotation>;
  isDraggingRef: React.RefObject<boolean>;
  resetView: () => void;
}

type DragMode = 'move' | 'rotate' | null;

export function useAvatarDrag(): UseAvatarDragResult {
  const offsetRef = useRef(new THREE.Vector3(0, 0, 0));
  const rotationRef = useRef<ModelRotation>({ ...DEFAULT_MODEL_ROTATION });
  const isDraggingRef = useRef(false);
  const modeRef = useRef<DragMode>(null);
  const dragStartRef = useRef({ x: 0, y: 0, ox: 0, oy: 0, rx: 0, ry: 0 });

  const resetView = useCallback(() => {
    offsetRef.current.set(0, 0, 0);
    rotationRef.current.x = 0;
    rotationRef.current.y = 0;
  }, []);

  useEffect(() => {
    const canvas = () => document.querySelector('canvas');
    let activePointerId: number | null = null;
    let activeButton: number | null = null;

    const onPointerDown = (e: PointerEvent) => {
      const el = canvas();
      const onCanvas = !!el && (e.target === el || el.contains(e.target as Node));
      if (!onCanvas || !el) return;

      // Ctrl + left drag or right-click drag rotates the model.
      if ((e.button === 0 && e.ctrlKey) || e.button === 2) {
        e.preventDefault();
        modeRef.current = 'rotate';
        isDraggingRef.current = true;
        activePointerId = e.pointerId;
        activeButton = e.button;
        dragStartRef.current = {
          x: e.clientX,
          y: e.clientY,
          ox: 0,
          oy: 0,
          rx: rotationRef.current.x,
          ry: rotationRef.current.y,
        };
        try { el.setPointerCapture(e.pointerId); } catch {}
        el.style.cursor = 'grabbing';
        return;
      }

      // Middle drag or plain left-drag on canvas repositions the avatar.
      if (e.button === 1 || (e.button === 0 && !e.ctrlKey)) {
        e.preventDefault();
        modeRef.current = 'move';
        isDraggingRef.current = true;
        activePointerId = e.pointerId;
        activeButton = e.button;
        dragStartRef.current = {
          x: e.clientX,
          y: e.clientY,
          ox: offsetRef.current.x,
          oy: offsetRef.current.y,
          rx: 0,
          ry: 0,
        };
        try { el.setPointerCapture(e.pointerId); } catch {}
        el.style.cursor = 'move';
      }
    };

    const onPointerMove = (e: PointerEvent) => {
      if (!isDraggingRef.current) return;
      if (activePointerId !== null && e.pointerId !== activePointerId) return;
      const dx = e.clientX - dragStartRef.current.x;
      const dy = e.clientY - dragStartRef.current.y;

      if (modeRef.current === 'move') {
        offsetRef.current.x = dragStartRef.current.ox + dx * DRAG.SENSITIVITY;
        offsetRef.current.y = dragStartRef.current.oy - dy * DRAG.SENSITIVITY;
        return;
      }

      if (modeRef.current === 'rotate') {
        const nextX = dragStartRef.current.rx + dy * CAMERA.ROTATE_SENSITIVITY;
        rotationRef.current.x = THREE.MathUtils.clamp(
          nextX, -CAMERA.PITCH_LIMIT_RAD, CAMERA.PITCH_LIMIT_RAD,
        );
        rotationRef.current.y = dragStartRef.current.ry + dx * CAMERA.ROTATE_SENSITIVITY;
      }
    };

    const endDrag = (e?: PointerEvent) => {
      if (!isDraggingRef.current) return;
      if (e && activePointerId !== null && e.pointerId !== activePointerId) return;
      if (e && activeButton !== null && e.button !== activeButton && e.type === 'pointerup') return;
      const el = canvas();
      if (el && activePointerId !== null) {
        try { el.releasePointerCapture(activePointerId); } catch {}
      }
      modeRef.current = null;
      isDraggingRef.current = false;
      activePointerId = null;
      activeButton = null;
      if (el) el.style.cursor = '';
    };

    const onContextMenu = (e: MouseEvent) => {
      const el = canvas();
      if (el && (e.target === el || el.contains(e.target as Node))) {
        e.preventDefault();
      }
    };

    const onAuxClick = (e: MouseEvent) => {
      if (e.button === 1) e.preventDefault();
    };

    const onWindowBlur = () => endDrag();

    window.addEventListener('pointerdown', onPointerDown);
    window.addEventListener('pointermove', onPointerMove);
    window.addEventListener('pointerup', endDrag);
    window.addEventListener('pointercancel', endDrag);
    window.addEventListener('blur', onWindowBlur);
    window.addEventListener('contextmenu', onContextMenu);
    window.addEventListener('auxclick', onAuxClick);

    return () => {
      window.removeEventListener('pointerdown', onPointerDown);
      window.removeEventListener('pointermove', onPointerMove);
      window.removeEventListener('pointerup', endDrag);
      window.removeEventListener('pointercancel', endDrag);
      window.removeEventListener('blur', onWindowBlur);
      window.removeEventListener('contextmenu', onContextMenu);
      window.removeEventListener('auxclick', onAuxClick);
    };
  }, []);

  return { offsetRef, rotationRef, isDraggingRef, resetView };
}
