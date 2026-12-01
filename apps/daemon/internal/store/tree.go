package store

// RunNode is a run with the invocations it delegated, in creation order.
type RunNode struct {
	Run
	Children []RunNode `json:"children,omitempty"`
}

func BuildRunTree(runs []Run) []RunNode {
	index := make(map[int64]Run, len(runs))
	for _, run := range runs {
		index[run.ID] = run
	}
	children := make(map[int64][]Run)
	roots := make([]Run, 0)
	for _, run := range runs {
		if run.ParentRunID != nil {
			parent, found := index[*run.ParentRunID]
			if found && parent.ID < run.ID && parent.TaskID == run.TaskID {
				children[parent.ID] = append(children[parent.ID], run)
				continue
			}
		}
		roots = append(roots, run)
	}
	var build func(Run) RunNode
	build = func(run Run) RunNode {
		node := RunNode{Run: run}
		for _, child := range children[run.ID] {
			node.Children = append(node.Children, build(child))
		}
		return node
	}
	tree := make([]RunNode, 0, len(roots))
	for _, run := range roots {
		tree = append(tree, build(run))
	}
	return tree
}
