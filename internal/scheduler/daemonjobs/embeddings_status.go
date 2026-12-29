package daemonjobs

import "go.kenn.io/msgvault/internal/vector"

func (a *Adapter) EmbeddingStatus() vector.EmbeddingStatus {
	if a == nil || a.Primary == nil {
		return vector.EmbeddingStatus{}
	}
	return a.Primary.EmbeddingStatus()
}
