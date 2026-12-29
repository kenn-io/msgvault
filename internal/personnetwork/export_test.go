package personnetwork

var LayerSourcesQuery = (*Reader).personNetworkLayerSourcesQuery

func (s *Reader) SetBoundsForTest(nodes, edges int) {
	s.maxNodes, s.maxEdges = nodes, edges
}

func (s *Reader) SetSourceReadHookForTest(fn func(limit, count int)) {
	s.onSourceRead = fn
}
