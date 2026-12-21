package bench

import "fmt"

func buildSelectQuery(tableRef, columnsExpr, whereClause string, fetchRows int, nolock bool) string {
	cols := "*"
	if columnsExpr != "" {
		cols = columnsExpr
	}
	topClause := ""
	if fetchRows > 0 {
		topClause = fmt.Sprintf("TOP (%d) ", fetchRows)
	}
	nolockHint := ""
	if nolock {
		nolockHint = " WITH (NOLOCK)"
	}
	query := fmt.Sprintf("SELECT %s%s FROM %s%s", topClause, cols, tableRef, nolockHint)
	if whereClause != "" {
		query += " WHERE " + whereClause
	}
	return query
}
