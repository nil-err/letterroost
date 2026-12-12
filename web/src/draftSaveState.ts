/**
 * Determines whether an in-flight draft save response may clear the composer's `dirty` flag.
 * Returns true ONLY when no newer edits occurred after the save request was initiated.
 */
export function shouldClearDirtyAfterSave(
  currentEditVersion: number,
  savingVersion: number,
): boolean {
  return currentEditVersion === savingVersion
}

/**
 * Advances the monotonically recorded saved edit version after a draft save succeeds.
 */
export function nextLastSavedVersion(
  previousSavedVersion: number,
  savingVersion: number,
): number {
  return Math.max(previousSavedVersion, savingVersion)
}
