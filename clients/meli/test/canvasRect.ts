// jsdom does not lay out the canvas's positioned DOM controls.
export function canvasRect(button: HTMLElement) {
  let x = 0, y = 0;
  for (let node: HTMLElement | null = button; node; node = node.parentElement) {
    x += parseFloat(node.style.left) || 0;
    y += parseFloat(node.style.top) || 0;
  }
  return { x, y, w: parseFloat(button.style.width), h: parseFloat(button.style.height) };
}
