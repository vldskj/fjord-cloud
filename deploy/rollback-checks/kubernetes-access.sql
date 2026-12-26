-- User clusters. A version without a kubeconfig for each member works in a cluster with the administrator's
-- certificate, which has no rights any more, and one without an etcd for each cluster would not look after it.
-- Without clusters there is nothing to go wrong: the rows of kubernetes_access go with their cluster, and an older
-- version does not touch the empty table.
SELECT id, project_id, name FROM kubernetes_clusters;
