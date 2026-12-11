// Declaration files take effect without being imported, so an unreachable
// one is not reported.
declare module "virtual:flags" {
  export const flag: boolean;
}
