package store

import (
	"context"

	"github.com/jackc/pgx/v5"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// NameHostVMs says what VMs and workers of Kubernetes clusters are called, by ID, and whose they are. A worker has its
// cluster's name. Those that are not there are left out.
func (p *Postgres) NameHostVMs(ctx context.Context, ids []string) (map[string]domain.HostVM, error) {
	vms, err := queryAll(ctx, p.pool, func(row pgx.CollectableRow) (domain.HostVM, error) {
		var vm domain.HostVM
		return vm, row.Scan(&vm.ID, &vm.Name, &vm.ProjectID, &vm.ProjectName, &vm.ClusterID, &vm.CreatedAt)
	}, `
SELECT found.id, found.name, projects.id, projects.name, found.cluster_id, found.created_at FROM (
  SELECT id, name, project_id, '' AS cluster_id, created_at FROM virtual_machines WHERE id = ANY($1)
  UNION ALL
  SELECT w.id, c.name, c.project_id, c.id, NULL FROM kubernetes_workers w JOIN kubernetes_clusters c ON c.id = w.cluster_id WHERE w.id = ANY($1)
) found JOIN projects ON projects.id = found.project_id`, ids)
	if err != nil {
		return nil, err
	}
	names := make(map[string]domain.HostVM, len(vms))
	for _, vm := range vms {
		names[vm.ID] = vm
	}
	return names, nil
}
