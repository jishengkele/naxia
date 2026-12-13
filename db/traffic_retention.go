package db

// EvidenceTrafficHashes returns the blob hashes that traffic evidence snapshots
// still point at.
//
// A snapshot stores the hash of a captured body rather than a copy, so the body
// itself stays in the traffic blob store. Traffic pruning deletes exchanges and
// then collects unreferenced blobs; without this list a prune would take the
// bytes a bound finding's proof depends on.
func (d *DB) EvidenceTrafficHashes() ([]string, error) {
	rows, err := d.Query(`
SELECT req_hash FROM traffic_evidence_snapshots WHERE COALESCE(req_hash,'') <> ''
UNION
SELECT resp_hash FROM traffic_evidence_snapshots WHERE COALESCE(resp_hash,'') <> ''`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// TaskOwnedHosts returns every host name (domain or IP) that an asset records,
// which is what "a task owns this host" means for traffic retention: those hosts
// stay reviewable while the task lives and are only deleted under disk pressure.
func (d *DB) TaskOwnedHosts() ([]string, error) {
	rows, err := d.Query(`
SELECT DISTINCT COALESCE(NULLIF(domain,''), NULLIF(ip,''))
FROM assets
WHERE COALESCE(domain,'') <> '' OR COALESCE(ip,'') <> ''`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}
