export interface DiffLine {
  line: string;
  changed: boolean;
}

const lines = (text: string): string[] => (text === '' ? [] : text.split('\n').map((line) => line.trimEnd()));

/**
 * The lines of two texts, marking on each side those outside their longest common run of lines, so a
 * line that only moved is marked too.
 */
export function lineDiff(before: string, after: string): { before: DiffLine[]; after: DiffLine[] } {
  const a = lines(before);
  const b = lines(after);
  const width = b.length + 1;
  // common[i * width + j] is how many lines a from i and b from j share, in order.
  const common = new Uint16Array((a.length + 1) * width);
  const at = (i: number, j: number): number => common[i * width + j] ?? 0;
  for (let i = a.length - 1; i >= 0; i--) {
    for (let j = b.length - 1; j >= 0; j--) {
      common[i * width + j] = a[i] === b[j] ? at(i + 1, j + 1) + 1 : Math.max(at(i + 1, j), at(i, j + 1));
    }
  }
  const out = {
    before: a.map((line) => ({ line, changed: true })),
    after: b.map((line) => ({ line, changed: true })),
  };
  for (let i = 0, j = 0; i < a.length && j < b.length; ) {
    const [x, y] = [out.before[i], out.after[j]];
    if (x && y && x.line === y.line) {
      x.changed = y.changed = false;
      i++;
      j++;
    } else if (at(i + 1, j) >= at(i, j + 1)) i++;
    else j++;
  }
  return out;
}
