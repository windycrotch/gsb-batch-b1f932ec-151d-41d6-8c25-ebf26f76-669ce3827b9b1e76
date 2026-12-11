import { live } from "./live.ts";
import { viaBarrel } from "./barrel/index.ts";
import type { AppConfig } from "./config-type.ts";

// The entry's own exports are used by whatever loads the app, so they are
// not checked. Its export * exposes the whole chain below it.
export * from "./exposed/index.ts";

export const app = () => {
  const config: AppConfig = { lazy: true };
  const lazy = import("./lazy.ts");
  return [live, viaBarrel, config, lazy];
};

// An import type without a member uses the whole module.
export type Whole = typeof import("./whole-module.ts");
