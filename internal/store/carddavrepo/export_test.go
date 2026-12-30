package carddavrepo

// SetPrepareTombstoneHookForTest pauses tombstone preparation after its
// unlocked identity read and before the ordered mutation transaction.
func (r *Repository) SetPrepareTombstoneHookForTest(fn func()) { r.prepareTombstoneHook = fn }
