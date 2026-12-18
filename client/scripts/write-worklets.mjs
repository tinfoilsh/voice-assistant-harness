// Writes the two worklets as files beside the built library, for a page that
// serves them itself instead of loading them from Blob URLs.
import { writeFileSync } from "node:fs";

import { CAPTURE_WORKLET, PLAYER_WORKLET } from "../dist/worklets.js";

writeFileSync(new URL("../dist/capture-worklet.js", import.meta.url), CAPTURE_WORKLET);
writeFileSync(new URL("../dist/player-worklet.js", import.meta.url), PLAYER_WORKLET);
