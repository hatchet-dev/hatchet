"use client";

import type { CSSProperties, ReactNode } from "react";
import {
  Flow,
  defineTrack,
  type FlowKeyframe,
  type FlowTrack,
} from "@/components/flow";
import styles from "./sandboxidentity.module.css";

const STAGE_W = 320;
const STAGE_H = 190;

const BOX_Y = 44;
const BOX_H = 96;
const WORKER = { x: 10, w: 80 };
const HATCHET = { x: 108, w: 104 };
const SANDBOX = { x: 230, w: 80 };
const mid = (b: { x: number; w: number }) => b.x + b.w / 2;

const TOP_Y = 76;
const BOTTOM_Y = 112;
const AGENT = { x: mid(WORKER), y: TOP_Y };
const TOOL = { x: mid(WORKER), y: BOTTOM_Y };
const HARNESS = { x: mid(SANDBOX), y: BOTTOM_Y };
const OPERATOR = { x: mid(HATCHET), y: TOP_Y };
const KEY_START = { x: HATCHET.x + HATCHET.w, y: TOP_Y };
const KEY_SLOT = { x: SANDBOX.x + 14, y: TOP_Y };
const CAPTION = { x: STAGE_W / 2, y: 164 };

const SPEED = 0.1;

type Pt = [number, number];

const travel = (t0: number, pts: Pt[], state: string): FlowKeyframe[] => {
  let travelled = 0;
  return pts.map(([x, y], i) => {
    if (i > 0) {
      travelled += Math.hypot(x - pts[i - 1][0], y - pts[i - 1][1]);
    }
    const kf: FlowKeyframe = {
      t: Math.round(t0 + travelled / SPEED),
      x,
      y,
      opacity: i === 0 || i === pts.length - 1 ? 0 : 1,
      ease: "linear",
    };
    return i === 0 ? { ...kf, state } : kf;
  });
};

const endOf = (kfs: FlowKeyframe[]) => kfs[kfs.length - 1].t;

const CREATE_AT = 800;
const CREATE = travel(
  CREATE_AT,
  [
    [WORKER.x + WORKER.w - 6, TOP_Y],
    [WORKER.x + WORKER.w, TOP_Y],
    [HATCHET.x, TOP_Y],
    [HATCHET.x + 6, TOP_Y],
  ],
  "call",
);

const OPERATOR_AT = endOf(CREATE) + 1400;
const KEY_MINTED = OPERATOR_AT + 900;
const KEY_LEAVES = KEY_MINTED + 600;
const KEY_LANDS = KEY_LEAVES + 800;

const RUN_AT = KEY_LANDS + 900;
const RUN = travel(
  RUN_AT,
  [
    [SANDBOX.x + 6, BOTTOM_Y],
    [SANDBOX.x, BOTTOM_Y],
    [HATCHET.x + HATCHET.w, BOTTOM_Y],
    [mid(HATCHET), BOTTOM_Y],
  ],
  "call",
);

const AUTH_AT = endOf(RUN) + 700;
const AUTH = travel(
  AUTH_AT,
  [
    [mid(HATCHET), BOTTOM_Y],
    [HATCHET.x, BOTTOM_Y],
    [WORKER.x + WORKER.w, BOTTOM_Y],
    [WORKER.x + WORKER.w - 6, BOTTOM_Y],
  ],
  "auth",
);

const CHECKED = endOf(AUTH) + 900;
const TOOL_DONE = CHECKED + 1000;
const FADE_AT = TOOL_DONE + 1300;
const DURATION = Math.ceil((FADE_AT + 800) / 100) * 100;
const POSTER_TIME = endOf(AUTH) + 400;

const still = (
  id: string,
  at: { x: number; y: number },
  states: [number, string][],
): FlowTrack =>
  defineTrack(id, [
    { t: 0, ...at, state: "idle" },
    ...states.map(([t, state]): FlowKeyframe => ({
      t,
      ...at,
      state,
      ease: "hold",
    })),
    { t: FADE_AT + 250, ...at, state: "idle", ease: "hold" },
    { t: DURATION, ...at, ease: "hold" },
  ]);

const AGENT_TRACK = still("agent", AGENT, [[CREATE_AT - 300, "running"]]);
const HARNESS_TRACK = still("harness", HARNESS, [
  [RUN_AT - 300, "running"],
  [TOOL_DONE, "done"],
]);
const TOOL_TRACK = still("tool", TOOL, [
  [endOf(AUTH), "checking"],
  [CHECKED, "running"],
  [TOOL_DONE, "done"],
]);
const OPERATOR_TRACK = still("operator", OPERATOR, [
  [OPERATOR_AT, "running"],
  [KEY_LANDS, "done"],
]);
const SANDBOX_TRACK = still(
  "sandbox",
  { x: mid(SANDBOX), y: BOX_Y + BOX_H / 2 },
  [[KEY_LANDS, "running"]],
);

const KEY_TRACK = defineTrack("key", [
  { t: KEY_MINTED, ...KEY_START, opacity: 0, state: "fresh" },
  { t: KEY_MINTED + 200, ...KEY_START, opacity: 1, ease: "linear" },
  { t: KEY_LEAVES, ...KEY_START, ease: "hold" },
  { t: KEY_LANDS, ...KEY_SLOT, ease: "inOut" },
  { t: KEY_LANDS + 500, ...KEY_SLOT, state: "held", ease: "hold" },
  { t: FADE_AT, ...KEY_SLOT, ease: "hold" },
  { t: FADE_AT + 450, ...KEY_SLOT, opacity: 0, ease: "linear" },
]);

const MSG_TRACKS: FlowTrack[] = [
  defineTrack("msg-create", CREATE),
  defineTrack("msg-run", RUN),
  defineTrack("msg-auth", AUTH),
];

const STEPS: { text: string; from: number; to: number }[] = [
  { text: "1 · create({ grant })", from: CREATE_AT, to: OPERATOR_AT },
  {
    text: "2 · operator issues a run token and starts the sandbox",
    from: OPERATOR_AT,
    to: RUN_AT,
  },
  { text: "3 · sandbox runs a granted workflow", from: RUN_AT, to: AUTH_AT },
  { text: "4 · handler reads the auth context", from: AUTH_AT, to: FADE_AT },
];

const CAPTION_TRACKS: FlowTrack[] = STEPS.map((s, i) =>
  defineTrack(`caption-${i}`, [
    { t: s.from - 150, ...CAPTION, opacity: 0 },
    { t: s.from, ...CAPTION, opacity: 1, ease: "linear" },
    { t: s.to - 300, ...CAPTION, ease: "hold" },
    { t: s.to - 150, ...CAPTION, opacity: 0, ease: "linear" },
  ]),
);

const fine = {
  fill: "none",
  strokeWidth: 1,
  vectorEffect: "non-scaling-stroke",
} as const;
const stroke = {
  fill: "none",
  strokeWidth: 1.5,
  vectorEffect: "non-scaling-stroke",
} as const;

const Chrome = () => (
  <svg viewBox={`0 0 ${STAGE_W} ${STAGE_H}`} aria-hidden="true">
    {[WORKER, HATCHET].map((b) => (
      <rect
        key={b.x}
        x={b.x}
        y={BOX_Y}
        width={b.w}
        height={BOX_H}
        className={styles.chromeStroke}
        {...stroke}
      />
    ))}
    {[TOP_Y, BOTTOM_Y].map((y) => (
      <g key={y}>
        <line
          x1={WORKER.x + WORKER.w + 2}
          y1={y}
          x2={HATCHET.x - 2}
          y2={y}
          className={styles.chromeDash}
          {...fine}
        />
        <line
          x1={HATCHET.x + HATCHET.w + 2}
          y1={y}
          x2={SANDBOX.x - 2}
          y2={y}
          className={styles.chromeDash}
          {...fine}
        />
      </g>
    ))}
  </svg>
);

const StageLabel = ({
  x,
  y,
  muted = false,
  children,
}: {
  x: number;
  y: number;
  muted?: boolean;
  children: ReactNode;
}) => (
  <div
    className={`${styles.stageLabel} ${muted ? styles.labelMuted : ""}`}
    style={{
      left: `calc(var(--flow-u) * ${x})`,
      top: `calc(var(--flow-u) * ${y})`,
    }}
  >
    {children}
  </div>
);

const ARIA_LABEL =
  "Animated diagram of sandbox identity. A task on your worker creates a sandbox with a grant. The sandbox operator inside Hatchet issues a run token, starts the sandbox and places the token inside it as HATCHET_CLIENT_TOKEN. The harness in the sandbox uses the token to run a granted workflow. Hatchet attaches the session and sandbox to that run as an auth context, and the withAuth handler on the worker reads it before the tool task runs.";

export const SandboxIdentity = ({ style }: { style?: CSSProperties }) => (
  <div className={styles.wrap} style={style}>
    <Flow.Root
      duration={DURATION}
      posterTime={POSTER_TIME}
      className={styles.root}
      aria-label={ARIA_LABEL}
    >
      <Flow.Stage width={STAGE_W} height={STAGE_H} className={styles.stage}>
        <Chrome />
        <StageLabel x={mid(WORKER)} y={30}>
          worker
        </StageLabel>
        <StageLabel x={mid(HATCHET)} y={30}>
          hatchet
        </StageLabel>
        <StageLabel x={mid(SANDBOX)} y={30}>
          sandbox
        </StageLabel>
        <StageLabel x={KEY_SLOT.x + 30} y={TOP_Y - 3} muted>
          run token
        </StageLabel>
        <Flow.Token track={SANDBOX_TRACK}>
          <div className={styles.box} />
        </Flow.Token>
        <Flow.Token track={OPERATOR_TRACK}>
          <div className={styles.operator}>sandbox operator</div>
        </Flow.Token>
        <Flow.Token track={AGENT_TRACK}>
          <div className={styles.pill}>agent task</div>
        </Flow.Token>
        <Flow.Token track={TOOL_TRACK}>
          <div className={styles.pill}>tool task</div>
        </Flow.Token>
        <Flow.Token track={HARNESS_TRACK}>
          <div className={styles.pill}>harness</div>
        </Flow.Token>
        <Flow.Token track={KEY_TRACK}>
          <div className={styles.key} />
        </Flow.Token>
        {MSG_TRACKS.map((track) => (
          <Flow.Token key={track.id} track={track}>
            <div className={styles.msg} />
          </Flow.Token>
        ))}
        {CAPTION_TRACKS.map((track, i) => (
          <Flow.Token key={track.id} track={track}>
            <div className={styles.caption}>{STEPS[i].text}</div>
          </Flow.Token>
        ))}
      </Flow.Stage>
    </Flow.Root>
  </div>
);
