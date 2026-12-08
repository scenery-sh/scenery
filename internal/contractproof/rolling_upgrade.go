package contractproof

import "fmt"

// VerifyRollingUpgrade proves rolling-upgrade safety of current against baseline
// across durable executions, projected OpenAPI 3.1.1 HTTP contracts, and SQL
// migrations.
func VerifyRollingUpgrade(baseline, current RollingUpgradeSnapshot) (RollingUpgradeReport, error) {
	if baseline.Manifest == nil || current.Manifest == nil {
		return RollingUpgradeReport{}, fmt.Errorf("both baseline and current compiled manifests are required")
	}
	report := RollingUpgradeReport{
		OK:               true,
		BaselineRef:      baseline.Ref,
		BaselineCommit:   baseline.Commit,
		BaselineRevision: baseline.Manifest.ContractRevision,
		CurrentRevision:  current.Manifest.ContractRevision,
		Findings:         []Finding{},
	}

	durableChecked, durableFindings := checkDurableRollingUpgrade(baseline.Manifest, current.Manifest)
	report.Summary.DurableExecutionsChecked = durableChecked
	report.Findings = append(report.Findings, durableFindings...)

	gatewaysChecked, opsChecked, openAPIFindings, err := checkOpenAPIRollingUpgrade(baseline, current)
	if err != nil {
		return RollingUpgradeReport{}, err
	}
	report.Summary.OpenAPIGatewaysChecked = gatewaysChecked
	report.Summary.OpenAPIOperationsChecked = opsChecked
	report.Findings = append(report.Findings, openAPIFindings...)

	sqlChecked, sqlFindings, err := checkSQLMigrationsRollingUpgrade(baseline.Migrations, current.Migrations)
	if err != nil {
		return RollingUpgradeReport{}, err
	}
	report.Summary.SQLMigrationsChecked = sqlChecked
	report.Findings = append(report.Findings, sqlFindings...)

	sortFindings(report.Findings)
	for _, f := range report.Findings {
		switch f.Severity {
		case "error":
			report.Summary.Errors++
			report.OK = false
		case "warning":
			report.Summary.Warnings++
		}
	}
	return report, nil
}
