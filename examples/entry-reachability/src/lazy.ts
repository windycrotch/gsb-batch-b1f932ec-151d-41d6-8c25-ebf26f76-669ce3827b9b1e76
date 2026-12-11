// Reached only through the dynamic import in main.ts, which uses the whole
// module.
export default function Lazy() {
  return 1;
}
export const loader = 2;
