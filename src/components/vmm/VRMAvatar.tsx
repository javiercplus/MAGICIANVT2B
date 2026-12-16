'use client';

import { useEffect, useRef, useState } from 'react';
import { useFrame, useThree } from '@react-three/fiber';
import * as THREE from 'three';
import type { VRM } from '@pixiv/three-vrm';
import { loadVRMFromUrl, type LoadVRMResult } from '@/lib/vrm/loadVRM';
import {
  gazeToHeadEuler,
  gazeToEyeEuler,
  smoothDampGaze,
  computeAutoBlink,
  randomNextBlinkDelay,
  applyStandPose,
  isVRM0,
} from '@/lib/vrm/gazeMath';
import { GAZE, LIPSYNC, AUTO_BLINK, SCENE, PHYSICS_INTERVAL, ZERO_VOWEL_WEIGHTS } from '@/lib/vrm/constants';
import type { GazeTarget, ShaderConfig, OptimizationConfig, MToonConfig, ModelRotation, WindConfig, CameraHome, VowelWeights } from '@/lib/vrm/constants';
import { createVRMFXUniforms, applyVRMMaterialFX, updateVRMFX, updateVRMOutline } from '@/lib/vrm/materialFX';
import { applyLowPowerMaterials, updateVRMSelective } from '@/lib/vrm/optimization';
import { applyMToonLook, prepareSceneMaterials } from '@/lib/vrm/mtoon';
import { applyVRMWind } from '@/lib/vrm/wind';

interface VRMAvatarProps {
  vrmUrl: string | null;
  gazeEnabled: boolean;
  autoBlinkEnabled: boolean;
  randomEyesEnabled: boolean;
  randomEyesIntensity: number;
  idleSwayEnabled: boolean;
  idleSwayIntensity: number;
  shaderConfig: ShaderConfig;
  optimization: OptimizationConfig;
  mtoon: MToonConfig;
  wind: WindConfig;
  rotationRef: React.RefObject<ModelRotation>;
  cameraHomeRef: React.RefObject<CameraHome | null>;
  gazeDesiredRef: React.RefObject<GazeTarget>;
  gazeCurrentRef: React.RefObject<GazeTarget>;
  mouthValueRef: React.RefObject<number>;
  vowelWeightsRef?: React.RefObject<VowelWeights>;
  avatarOffsetRef: React.RefObject<THREE.Vector3>;
  faceWeights: Record<string, number>;
  meshVisibility?: Record<string, boolean>;
  onLoaded?: (result: LoadVRMResult) => void;
  onError?: (err: Error) => void;
}

export function VRMAvatar(props: VRMAvatarProps) {
  const {
    vrmUrl, gazeEnabled, autoBlinkEnabled, randomEyesEnabled, randomEyesIntensity, idleSwayEnabled, idleSwayIntensity,
    shaderConfig, optimization, mtoon, wind, rotationRef, cameraHomeRef,
    gazeDesiredRef, gazeCurrentRef, mouthValueRef, vowelWeightsRef, avatarOffsetRef, faceWeights, meshVisibility,
    onLoaded, onError,
  } = props;

  const [scene, setScene] = useState<THREE.Group | null>(null);
  const groupRef = useRef<THREE.Group>(null);
  const fxUniforms = useRef(createVRMFXUniforms());
  const vrmRef = useRef<VRM | null>(null);
  const lastMouthRef = useRef(0);
  const lastVowelsRef = useRef<VowelWeights>({ ...ZERO_VOWEL_WEIGHTS });
  const lastBlinkRef = useRef(0);
  const lastFaceRef = useRef<Record<string, number>>(faceWeights);
  const vrm0Ref = useRef(false);
  const physicsAccRef = useRef(0);
  const headBoneRef = useRef<THREE.Object3D | null>(null);
  const neckBoneRef = useRef<THREE.Object3D | null>(null);
  const leftEyeBoneRef = useRef<THREE.Object3D | null>(null);
  const rightEyeBoneRef = useRef<THREE.Object3D | null>(null);
  const hipsBoneRef = useRef<THREE.Object3D | null>(null);
  const spineBoneRef = useRef<THREE.Object3D | null>(null);
  const blinkStateRef = useRef({
    elapsed: 0,
    nextDelay: randomNextBlinkDelay(),
  });
  const randomEyesStateRef = useRef({
    elapsed: 0,
    nextDelay: 1.0 + Math.random() * 2.0,
    target: { x: 0, y: 0 } as GazeTarget,
  });

  const { camera } = useThree();
  const cameraRef = useRef(camera);
  useEffect(() => {
    cameraRef.current = camera;
  }, [camera]);

  useEffect(() => {
    if (!vrmUrl) {
      vrmRef.current = null;
      cameraHomeRef.current = null;
      vrm0Ref.current = false;
      headBoneRef.current = null;
      neckBoneRef.current = null;
      leftEyeBoneRef.current = null;
      rightEyeBoneRef.current = null;
      hipsBoneRef.current = null;
      spineBoneRef.current = null;
      return;
    }

    let cancelled = false;
    loadVRMFromUrl(vrmUrl)
      .then((result: LoadVRMResult) => {
        if (cancelled) return;
        const { scene: vrmScene, vrm } = result;
        vrmRef.current = vrm;
        headBoneRef.current = vrm.humanoid?.getNormalizedBoneNode('head') ?? null;
        neckBoneRef.current = vrm.humanoid?.getNormalizedBoneNode('neck') ?? null;
        leftEyeBoneRef.current = vrm.humanoid?.getNormalizedBoneNode('leftEye') ?? null;
        rightEyeBoneRef.current = vrm.humanoid?.getNormalizedBoneNode('rightEye') ?? null;
        hipsBoneRef.current = vrm.humanoid?.getNormalizedBoneNode('hips') ?? null;
        spineBoneRef.current = vrm.humanoid?.getNormalizedBoneNode('spine') ?? null;
        applyStandPose(vrm);
        vrm0Ref.current = isVRM0(vrm);
        // Start every new model from a neutral face: no leftover blink/mouth
        // pose from the previous avatar, and physics accumulators reset.
        blinkStateRef.current = { elapsed: 0, nextDelay: randomNextBlinkDelay() };
        lastMouthRef.current = 0;
        lastVowelsRef.current = { ...ZERO_VOWEL_WEIGHTS };
        lastBlinkRef.current = 0;
        physicsAccRef.current = 0;
        // Post-processing tone maps once (OutputPass). Materials must not do it
        // again or colors get washed out; MToon also gets its color textures
        // flagged as sRGB here.
        prepareSceneMaterials(vrm.scene);
        applyMToonLook(vrm, mtoon);
        applyVRMMaterialFX(vrm, fxUniforms.current);

        vrmScene.updateMatrixWorld(true);
        const head = headBoneRef.current;
        if (head) {
          const headWorldPos = new THREE.Vector3();
          head.getWorldPosition(headWorldPos);
          const activeCamera = cameraRef.current;
          const target = new THREE.Vector3(0, headWorldPos.y - 0.15, headWorldPos.z);
          activeCamera.position.set(0, headWorldPos.y - 0.05, headWorldPos.z + SCENE.CAMERA_DISTANCE);
          activeCamera.lookAt(target);
          activeCamera.updateProjectionMatrix();
          cameraHomeRef.current = { position: activeCamera.position.clone(), target };
        }
        setScene(vrmScene);
        onLoaded?.(result);
      })
      .catch((err: unknown) => {
        if (cancelled) return;
        onError?.(err instanceof Error ? err : new Error(String(err)));
      });

    return () => {
      cancelled = true;
      setScene(null);
      vrmRef.current = null;
      vrm0Ref.current = false;
      headBoneRef.current = null;
      neckBoneRef.current = null;
      leftEyeBoneRef.current = null;
      rightEyeBoneRef.current = null;
      hipsBoneRef.current = null;
      spineBoneRef.current = null;
    };
  }, [vrmUrl]);

  // Mesh Visibility: apply mesh toggles from the Meshes panel live.
  useEffect(() => {
    const vrm = vrmRef.current;
    if (!vrm || !meshVisibility) return;
    vrm.scene.traverse((obj) => {
      const mesh = obj as THREE.Mesh;
      if (mesh.isMesh && meshVisibility[mesh.uuid] !== undefined) {
        mesh.visible = meshVisibility[mesh.uuid];
      }
    });
  }, [meshVisibility]);

  // VRM Boost: swap MToon <-> MeshLambertMaterial live, without reloading.
  useEffect(() => {
    const vrm = vrmRef.current;
    if (!vrm || !scene) return;
    applyLowPowerMaterials(vrm, optimization.mtoonLowPower);
  }, [scene, optimization.mtoonLowPower]);

  // MToon look overrides (toon steps, GI, rim, color boost) apply live.
  useEffect(() => {
    const vrm = vrmRef.current;
    if (!vrm || !scene) return;
    prepareSceneMaterials(vrm.scene);
    applyMToonLook(vrm, mtoon);
  }, [scene, mtoon]);

  useFrame((state, delta) => {
    const vrm = vrmRef.current;
    if (!vrm) return;
    const dt = Math.min(delta, 1 / 30);

    const group = groupRef.current;
    if (group) {
      const offset = avatarOffsetRef.current;
      if (offset) group.position.set(offset.x, offset.y, offset.z);
      const rotation = rotationRef.current;
      if (rotation) group.rotation.set(rotation.x, rotation.y, 0);
    }

    // Wind affects the spring bones; apply before vrm.update().
    applyVRMWind(vrm, wind, state.clock.elapsedTime);

    let desired: GazeTarget;
    if (randomEyesEnabled) {
      const rs = randomEyesStateRef.current;
      rs.elapsed += dt;
      if (rs.elapsed >= rs.nextDelay) {
        rs.elapsed = 0;
        rs.nextDelay = 1.0 + Math.random() * 2.0;
        rs.target.x = (Math.random() * 2 - 1) * randomEyesIntensity;
        rs.target.y = (Math.random() * 2 - 1) * randomEyesIntensity;
      }
      desired = rs.target;
    } else if (gazeEnabled) {
      desired = gazeDesiredRef.current;
    } else {
      desired = { x: 0, y: 0 } as GazeTarget;
    }

    gazeCurrentRef.current = smoothDampGaze(
      gazeCurrentRef.current, desired, GAZE.LERP_SPEED, dt
    );

    // VRM 0.x normalized bones mirror X, which inverts up/down on head & eyes.
    const flipPitch = vrm0Ref.current;

    const head = headBoneRef.current;
    if (head) head.quaternion.setFromEuler(gazeToHeadEuler(gazeCurrentRef.current, GAZE.HEAD_ROT_LIMIT_DEG, flipPitch));

    const neck = neckBoneRef.current;
    if (neck) {
      const neckLimit = GAZE.HEAD_ROT_LIMIT_DEG * (1 - GAZE.HEAD_RATE);
      neck.quaternion.setFromEuler(gazeToHeadEuler(gazeCurrentRef.current, neckLimit, flipPitch));
    }

    const leftEye = leftEyeBoneRef.current;
    const rightEye = rightEyeBoneRef.current;
    if (leftEye && rightEye) {
      const euler = gazeToEyeEuler(gazeCurrentRef.current, flipPitch);
      leftEye.quaternion.setFromEuler(euler);
      rightEye.quaternion.setFromEuler(euler);
    }

    // Manual Face-tab blend shapes. Applied before lipsync/blink so the
    // automatic mouth and blink channels still take priority.
    const face = faceWeights;
    for (const name in face) {
      try { vrm.expressionManager?.setValue(name, face[name]); } catch {}
    }
    const faceChanged = lastFaceRef.current !== face;
    lastFaceRef.current = face;

    const wantMouth = mouthValueRef.current ?? 0;
    const vw = vowelWeightsRef?.current;
    let vowelsChanged = false;
    if (vw) {
      const prevV = lastVowelsRef.current;
      for (const preset of LIPSYNC.VOWEL_PRESETS) {
        const val = vw[preset];
        if (Math.abs(val - prevV[preset]) > 0.004) {
          vowelsChanged = true;
        }
        prevV[preset] = val;
        try {
          vrm.expressionManager?.setValue(preset, val);
        } catch {}
      }
    } else {
      try {
        vrm.expressionManager?.setValue(LIPSYNC.MOUTH_OPEN_PRESET, wantMouth);
      } catch {}
    }

    let wantBlink = lastBlinkRef.current;
    if (autoBlinkEnabled) {
      const bs = blinkStateRef.current;
      bs.elapsed += dt;
      const result = computeAutoBlink(bs.elapsed, bs.nextDelay);
      if (result) {
        if (result.isComplete) {
          bs.elapsed = 0;
          bs.nextDelay = randomNextBlinkDelay();
        }
        wantBlink = result.value;
      } else {
        wantBlink = 0;
      }
      try { vrm.expressionManager?.setValue(AUTO_BLINK.BLINK_PRESET, wantBlink); } catch {}
    }

    // Blend-shape optimization: expressions are only re-solved (morphTarget
    // influences rewritten) when the target weights actually move.
    const expressionsDirty =
      faceChanged ||
      vowelsChanged ||
      Math.abs(wantMouth - lastMouthRef.current) > 0.004 ||
      Math.abs(wantBlink - lastBlinkRef.current) > 0.004;
    lastMouthRef.current = wantMouth;
    lastBlinkRef.current = wantBlink;

    const hips = hipsBoneRef.current;
    const spine = spineBoneRef.current;

    if (hips && spine) {
      if (idleSwayEnabled) {
        const time = performance.now() * 0.001;
        const speed = 1.0;
        const swayAmount = idleSwayIntensity;
        hips.rotation.z = Math.sin(time * speed) * swayAmount;
        spine.rotation.z = Math.sin(time * speed + Math.PI) * (swayAmount * 0.5);
      } else {
        hips.rotation.z = 0;
        spine.rotation.z = 0;
      }
    }

    // Physics quality: throttle the spring-bone solver. When idle, back off
    // further. springDelta passes the accumulated time so physics stays stable.
    const physicsInterval = PHYSICS_INTERVAL[optimization.physicsQuality];
    let skipSpringBones = false;
    let springDelta: number | undefined;
    if (physicsInterval > 0) {
      physicsAccRef.current += dt;
      const idle = Math.abs(wantMouth) < 0.02 && !idleSwayEnabled;
      const effective = idle ? physicsInterval * 3 : physicsInterval;
      if (physicsAccRef.current < effective) {
        skipSpringBones = true;
      } else {
        springDelta = physicsAccRef.current;
        physicsAccRef.current = 0;
      }
    }

    updateVRMSelective(vrm, dt, {
      skipExpressions: optimization.morphOptimization && !expressionsDirty,
      skipSpringBones,
      springDelta,
    });
    updateVRMFX(fxUniforms.current, shaderConfig, state.clock.elapsedTime);
    updateVRMOutline(vrm, shaderConfig);
  });

  return scene ? (
    <group ref={groupRef}>
      <primitive object={scene} />
    </group>
  ) : null;
}
