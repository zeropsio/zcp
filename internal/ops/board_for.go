package ops

import (
	"context"
)

// BoardFor is the Mate a Chief's board task names to take it: its project and
// its name as the person knows it. The person's Put on board writes the task
// on that Mate's application's board for it (docs/spec-mate.md §6.11).
type BoardFor struct {
	ProjectID string `json:"projectId"`
	MateName  string `json:"mateName"`
}

// ProposeBoardTaskFor checks a Chief's board task for mate, a Mate among the
// projects the person reaches and never the Chief, and writes nothing: one
// task, its title and brief as NewBoardProposal checks them.
func ProposeBoardTaskFor(ctx context.Context, src OrgSource, mate, title, brief string) (BoardProposal, error) {
	proposal, err := NewBoardProposal(title, brief)
	if err != nil {
		return BoardProposal{}, err
	}
	snap, err := readOrgSnapshot(ctx, src)
	if err != nil {
		return BoardProposal{}, err
	}
	p, err := snap.mate(mate)
	if err != nil {
		return BoardProposal{}, err
	}
	proposal.For = &BoardFor{ProjectID: p.ID, MateName: p.Class.MateName}
	return proposal, nil
}
