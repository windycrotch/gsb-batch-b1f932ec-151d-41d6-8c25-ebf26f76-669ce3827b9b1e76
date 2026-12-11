// Module augmentations take effect without the file being imported, so an
// unreachable augmentation file is not reported.
declare global {
  var __slopFlag: boolean;
}

export {};
