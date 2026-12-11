import { usedByDeadCode } from "./live.ts";
import { helper } from "./helper.ts";

// Nothing reachable from an entry point imports this file, so it is
// reported, and its imports do not keep live.ts or helper.ts alive.
export const dead = usedByDeadCode + helper;
