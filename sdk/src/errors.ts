export type ErrorCode =
  | "INVALID_ARGUMENT" | "BINARY_UNAVAILABLE" | "ENGINE_INCOMPATIBLE" | "ENGINE_TIMEOUT"
  | "ENGINE_PROTOCOL_ERROR" | "ENGINE_ERROR" | "AUTHENTICATION_FAILED"
  | "INVALID_FORMAT" | "PROJECT_BUSY" | "LOBBY_NOT_FOUND" | "LOBBY_EXISTS" | "YAP_NOT_FOUND"
  | "YAP_EXISTS" | "FILE_NOT_FOUND" | "FILE_EXISTS" | "PERMISSION_DENIED"
  | "INVALID_BACKUP" | "INVALID_CURSOR" | "EXPORT_FAILED"
  | "SYNC_NOT_ENABLED" | "SYNC_IDENTITY_UNAVAILABLE" | "SYNC_ALREADY_ENABLED"
  | "SYNC_CONFLICT" | "SYNC_CONFLICT_NOT_FOUND" | "SYNC_INVALID_STATE"
  | "SYNC_HISTORY_LIMIT" | "SYNC_UNSUPPORTED_KEY" | "SYNC_STALE_MEMBERSHIP"
  | "SYNC_NOT_MEMBER" | "SYNC_PERMISSION_DENIED" | "SYNC_INVALID_MEMBERSHIP"
  | "SYNC_INVALID_SIGNATURE" | "SYNC_INVALID_OPERATION" | "SYNC_OPERATION_COLLISION"
  | "SYNC_MERGE_LIMIT" | "SYNC_INVALID_TRANSITION" | "SYNC_INVALID_CHECKPOINT"
  | "SYNC_INVALID_VALUE"
  // Mini Cloud codes. The first seven mirror the API error codes exactly,
  // so a caller can branch on the same strings the server sends.
  | "MISSING_API_KEY" | "INVALID_API_KEY" | "NOT_FOUND" | "VERSION_CONFLICT"
  | "PROJECT_LIMIT_REACHED" | "STORAGE_LIMIT_REACHED" | "VALIDATION_FAILED"
  | "CLOUD_UNREACHABLE" | "CLOUD_HTTP_ERROR";

export class RizzbaseError extends Error {
  constructor(
    message: string,
    public readonly code: ErrorCode,
    options?: ErrorOptions,
    public readonly context?: Record<string, unknown>,
  ) {
    super(message, options);
    this.name = "RizzbaseError";
  }
}
