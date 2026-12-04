export const paragraphFont = "450 15px Inter, system-ui, sans-serif";
export const paragraphLeading = 22;

export interface TextLine {
  offset: number;
  text: string;
}

// Source offsets stay valid across reflow, including empty lines, indentation,
// repeated whitespace, and identifiers which must wrap within a single word.
export function paragraphLines(
  c: CanvasRenderingContext2D,
  source: string,
  width: number,
) {
  const lines: TextLine[] = [];
  function paragraph(from: number, end: number) {
    if (from === end) {
      lines.push({ offset: from, text: "" });
      return;
    }
    const ends = [from];
    for (let i = from; i < end;) {
      i += source.codePointAt(i)! > 0xffff ? 2 : 1;
      ends.push(i);
    }
    for (let start = 0; start < ends.length - 1;) {
      let low = start + 1,
        high = Math.min(ends.length - 1, low + 32);
      const fits = (last: number) =>
        c.measureText(source.slice(ends[start]!, ends[last]!)).width <= width;
      while (high < ends.length - 1 && fits(high)) {
        low = high;
        high = Math.min(ends.length - 1, start + (high - start) * 2);
      }
      while (low < high) {
        const m = Math.ceil((low + high) / 2);
        if (fits(m)) low = m;
        else high = m - 1;
      }
      let next = low;
      if (low < ends.length - 1 && !/\s/.test(source[ends[low]!]!)) {
        for (let j = low; j > start; j--) {
          if (/\s/.test(source[ends[j]! - 1]!)) {
            next = j;
            break;
          }
        }
      }
      lines.push({
        offset: ends[start]!,
        text: source.slice(ends[start]!, ends[next]!),
      });
      start = next;
    }
  }
  c.save();
  c.font = paragraphFont;
  let from = 0;
  for (const match of source.matchAll(/\r\n|[\n\r]/g)) {
    paragraph(from, match.index!);
    from = match.index! + match[0].length;
  }
  paragraph(from, source.length);
  c.restore();
  return lines;
}
