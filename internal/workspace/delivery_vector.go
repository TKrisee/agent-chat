package workspace

import "context"

// DeliveryTarget snapshots a specific clean, verified checkout.
func (m *Manager) DeliveryTarget(ctx context.Context, project Project) (string, error) {
	if err := m.verifyProject(ctx, project); err != nil {
		return "", err
	}
	if err := m.targetClean(ctx, project); err != nil {
		return "", err
	}
	return m.targetTip(ctx, project)
}
