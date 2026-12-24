package workspace

import "context"

// A gitlink in another repository is not a reachability root. Keep one pin
// ref per attached parent in each changed child's own repository, moved to
// the commit the parent's private ref now records.
func (m *Manager) syncChildPins(ctx context.Context, parent Project, before, after string) error {
	if len(parent.Submodules) == 0 {
		return nil
	}
	old, err := m.boundLinks(ctx, parent, before)
	if err != nil {
		return err
	}
	next, err := m.boundLinks(ctx, parent, after)
	if err != nil {
		return err
	}
	for _, s := range parent.Submodules {
		if old[s.Path] == next[s.Path] {
			continue
		}
		if _, err := m.line(ctx, s.Repository.Folder, "update-ref", parent.childPinRef(), next[s.Path]); err != nil {
			return err
		}
	}
	return nil
}

// childPinRef is the project's pin ref inside each of its submodules.
func (p Project) childPinRef() string {
	return "refs/agentchat/submodules/" + p.AttachmentID
}

// AdoptDelivery returns the next milestone's base after a published local
// delivery: the delivered commit becomes the private integration tip, so the
// next workers start from exactly what was delivered and the next delivery
// re-applies only its own commits.
func (m *Manager) AdoptDelivery(ctx context.Context, parent Project, d Delivery) (string, error) {
	if len(d.Branches) != 0 {
		return d.Tip, nil
	}
	return d.Candidate, m.Advance(ctx, parent, d.Tip, d.Candidate)
}
