package engine

func (s *schemaDef) rootNode() *Node { return s.root }

func SchemaDefinition(root *Node) Schema {
	return &schemaDef{
		root: root,
	}
}

// structural is what variablesFor checks of the root alone: which attributes vary by
// two variables or more, and whether every attribute varies only by what the root
// declares.
func (s *schemaDef) structural() ([]*Attribute, error) {
	s.walked.Do(func() {
		s.variesErr = checkVaries(s.root)
		s.variesByTwo = variesByMore(s.root)
	})
	return s.variesByTwo, s.variesErr
}
