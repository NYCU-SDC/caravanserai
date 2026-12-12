package postgres

import (
	"context"
	"fmt"
	"slices"

	v1 "NYCU-SDC/caravanserai/api/v1"
	"NYCU-SDC/caravanserai/internal/store"

	"github.com/jackc/pgx/v5"
)

func projectHosts(project *v1.Project) []string {
	hosts := make([]string, 0, len(project.Spec.Ingress))
	for _, ingress := range project.Spec.Ingress {
		hosts = append(hosts, v1.ResolveIngressHost(ingress.Host, project.Name))
	}
	// Every writer acquires hosts in the same order to avoid deadlocks when
	// requests list overlapping hosts in different orders. One Project may have
	// several ingress entries for a host, but it needs only one claim.
	slices.Sort(hosts)
	return slices.Compact(hosts)
}

// replaceProjectHosts runs in the transaction that writes the Project spec.
func replaceProjectHosts(ctx context.Context, tx pgx.Tx, project *v1.Project) error {
	hosts := projectHosts(project)
	for _, host := range hosts {
		// Retaining our own host is allowed; a conflict owned by another UID must
		// never be reassigned. Acquire new hosts before releasing removed ones so
		// even a failed replacement leaves the original ownership intact.
		tag, err := tx.Exec(ctx, `INSERT INTO project_hosts (host, project_uid) VALUES ($1, $2)
   ON CONFLICT (host) DO UPDATE SET project_uid = EXCLUDED.project_uid
   WHERE project_hosts.project_uid = EXCLUDED.project_uid`, host, project.UID)
		if err != nil {
			return fmt.Errorf("postgres: claim hostname %q: %w", host, err)
		}
		if tag.RowsAffected() == 0 {
			return fmt.Errorf("%w: %q", store.ErrHostnameConflict, host)
		}
	}
	_, err := tx.Exec(ctx, `DELETE FROM project_hosts
  WHERE project_uid = $1 AND NOT (host = ANY($2::text[]))`, project.UID, hosts)
	if err != nil {
		return fmt.Errorf("postgres: release project hostnames: %w", err)
	}
	return nil
}
