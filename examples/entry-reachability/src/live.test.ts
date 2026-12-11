import { live } from "./live.ts";
import { fixture } from "./fixture.ts";

// Test files are entry points: what they import is alive and their uses
// count, but their own exports are not checked.
export const check = [live, fixture];
