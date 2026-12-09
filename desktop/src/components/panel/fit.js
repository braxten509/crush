// Where the phone's picture sits in a recording's frame (owner, 2026-12-09).
// Android's recorder keeps one frame size, so a turned phone's picture is
// shrunk into the middle of it with black all around; a square recording
// holds the upright picture as a centered column and the turned one as a
// centered band. The video viewer zooms to the box the picture fills.

const BLACK = 24; // the brightest colour value still counted as black
const SAMPLE = 240; // long side of the small copy a frame is checked in
const EDGE = 3; // small-copy pixels of blur allowed past a box's edge

// A width × height box fitted inside the frame, centered.
function fitted(frameWidth, frameHeight, width, height) {
  const scale = Math.min(frameWidth / width, frameHeight / height);
  const w = Math.round(width * scale);
  const h = Math.round(height * scale);
  return { x: Math.round((frameWidth - w) / 2), y: Math.round((frameHeight - h) / 2), width: w, height: h };
}

/**
 * The boxes the phone's picture can fill in a width × height frame, upright
 * and turned, leaving out any that is the whole frame. `screen` is the
 * phone's own size ({ width, height }) when known; without it the frame is
 * the upright screen.
 */
export function pictureBoxes(width, height, screen) {
  if (!width || !height) return [];
  const upright = screen?.width && screen?.height ? screen : { width, height };
  return [fitted(width, height, upright.width, upright.height), fitted(width, height, upright.height, upright.width)].filter(
    (box) => box.width < width * 0.98 || box.height < height * 0.98,
  );
}

let canvas = null;

/**
 * The box of `boxes` the frame now shown in `video` fills (everything
 * outside it black), null for the whole frame, or `current` when the frame
 * is all black or can't be read. When several boxes fit, `current` if it
 * is one of them, else the whole frame.
 */
export function pictureBox(video, boxes, current) {
  const width = video?.videoWidth;
  const height = video?.videoHeight;
  if (!boxes.length || !width || !height || video.readyState < 2) return current;
  const scale = SAMPLE / Math.max(width, height);
  const w = Math.max(1, Math.round(width * scale));
  const h = Math.max(1, Math.round(height * scale));
  canvas ??= document.createElement("canvas");
  canvas.width = w;
  canvas.height = h;
  const context = canvas.getContext("2d", { willReadFrequently: true });
  let pixels;
  try {
    context.drawImage(video, 0, 0, w, h);
    pixels = context.getImageData(0, 0, w, h).data;
  } catch {
    return current;
  }
  // The smallest rectangle holding every pixel that isn't black.
  let left = w;
  let right = -1;
  let top = h;
  let bottom = -1;
  for (let y = 0; y < h; y++) {
    for (let x = 0; x < w; x++) {
      const at = (y * w + x) * 4;
      if (pixels[at] > BLACK || pixels[at + 1] > BLACK || pixels[at + 2] > BLACK) {
        if (x < left) left = x;
        if (x > right) right = x;
        if (y < top) top = y;
        if (y > bottom) bottom = y;
      }
    }
  }
  if (right < 0) return current;
  const holds = (box) =>
    left >= box.x * scale - EDGE && right <= (box.x + box.width) * scale + EDGE && top >= box.y * scale - EDGE && bottom <= (box.y + box.height) * scale + EDGE;
  const fits = boxes.filter(holds);
  if (fits.length === 1) return fits[0];
  // Picture only where both boxes overlap: either could be right.
  return current && fits.includes(current) ? current : null;
}
