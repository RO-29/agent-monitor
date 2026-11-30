import { useState } from "react";

// 18 hues; one per project name, the same on every load.
const HUES = [0, 20, 35, 48, 60, 85, 130, 155, 172, 188, 200, 215, 232, 255, 275, 295, 320, 342];

export function projectHue(name: string): number {
  let i = 0;
  for (const ch of name.toLowerCase()) i = (i * 31 + (ch.codePointAt(0) || 0)) % HUES.length;
  return HUES[i];
}

/** Two letters: the first letter, then a digit in the first word, the first letter of the last word, or the word's last letter. */
export function projectMonogram(name: string): string {
  const words = name.normalize("NFKC").split(/[\s._/-]+/).filter(Boolean);
  if (!words.length) return "?";
  const w = [...words[0]];
  const first = w[0];
  if (/\p{Script=Han}|\p{Script=Hiragana}|\p{Script=Katakana}|\p{Script=Hangul}/u.test(first)) return first;
  const digit = w.slice(1).find((c) => /\d/.test(c));
  const second = digit || (words.length > 1 ? [...words[words.length - 1]][0] : w.length > 1 ? w[w.length - 1] : "");
  return (first + (second || "")).toUpperCase();
}

const failed = new Set<string>();

/** The project's own favicon when the daemon finds one, else a coloured monogram. */
export function ProjectIcon({ name, cwd, size = 14 }: { name: string; cwd?: string; size?: number }) {
  const [bad, setBad] = useState(() => !cwd || failed.has(cwd));
  const label = name || "no project";
  if (cwd && !bad) {
    return (
      <img
        className="pjic pjimg"
        src={`/api/project/icon?cwd=${encodeURIComponent(cwd)}`}
        width={size}
        height={size}
        alt=""
        loading="lazy"
        onError={() => {
          failed.add(cwd);
          setBad(true);
        }}
      />
    );
  }
  return (
    <span className="pjic pjmono" style={{ "--pjh": projectHue(label), width: size, height: size } as React.CSSProperties} aria-hidden>
      {projectMonogram(label)}
    </span>
  );
}
