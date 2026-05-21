package main

import (
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	_ "github.com/denisenkom/go-mssqldb"
	_ "github.com/go-sql-driver/mysql"
	_ "github.com/lib/pq"
	"github.com/xuri/excelize/v2"
	"gopkg.in/yaml.v3"
)

const (
	defaultBatchSize = 5000
	sourceName       = "源库"
	targetName       = "目标库"
	statusSame       = "一致"
	statusDifferent  = "不一致"
	statusMissSource = "源库缺失"
	statusMissTarget = "目标库缺失"
)

type Config struct {
	Source          DBConfig      `yaml:"source"`
	Target          DBConfig      `yaml:"target"`
	Output          string        `yaml:"output"`
	OnlyDifferences bool          `yaml:"only_differences"`
	Tables          []TableConfig `yaml:"tables"`
}

type DBConfig struct {
	Driver string `yaml:"driver"`
	DSN    string `yaml:"dsn"`
}

type TableConfig struct {
	Name          string   `yaml:"name"`
	Sheet         string   `yaml:"sheet"`
	PrimaryKey    string   `yaml:"primary_key"`
	PrimaryKeys   []string `yaml:"primary_keys"`
	IncludeFields []string `yaml:"include_fields"`
	ExcludeFields []string `yaml:"exclude_fields"`
	Where         string   `yaml:"where"`
	BatchSize     int      `yaml:"batch_size"`
}

type DataRow struct {
	Values map[string]string
	RawPK  any
}

type SheetWriter struct {
	file         *excelize.File
	stream       *excelize.StreamWriter
	sheet        string
	headers      []string
	rowIndex     int
	diffStyle    int
	missingStyle int
}

type CompareStats struct {
	SourceScanned int64
	TargetScanned int64
	DiffRecords   int64
	MissingSource int64
	MissingTarget int64
	WrittenRows   int64
}

func main() {
	configPath := flag.String("config", "config.yaml", "YAML config file path")
	flag.Parse()

	cfg, err := loadConfig(*configPath)
	if err != nil {
		log.Fatal(err)
	}
	if err := cfg.validate(); err != nil {
		log.Fatal(err)
	}

	source, err := sql.Open(cfg.Source.Driver, cfg.Source.DSN)
	if err != nil {
		log.Fatal(err)
	}
	defer source.Close()

	target, err := sql.Open(cfg.Target.Driver, cfg.Target.DSN)
	if err != nil {
		log.Fatal(err)
	}
	defer target.Close()

	if err := source.Ping(); err != nil {
		log.Fatalf("source database ping failed: %v", err)
	}
	if err := target.Ping(); err != nil {
		log.Fatalf("target database ping failed: %v", err)
	}

	report := excelize.NewFile()
	defaultSheet := report.GetSheetName(0)
	hasSheet := false

	for _, table := range cfg.Tables {
		table.normalize()
		log.Printf("[%s] 开始比对", table.Name)
		stats, err := compareTableStreaming(report, source, target, cfg.Source.Driver, cfg.Target.Driver, table, cfg.OnlyDifferences)
		if err != nil {
			log.Fatalf("compare table %s failed: %v", table.Name, err)
		}
		log.Printf("[%s] 完成，源库扫描 %d 行，目标库反向扫描 %d 行，差异记录 %d 条，目标库缺失 %d 条，源库缺失 %d 条，Excel 写入 %d 行",
			table.Name, stats.SourceScanned, stats.TargetScanned, stats.DiffRecords, stats.MissingTarget, stats.MissingSource, stats.WrittenRows)
		hasSheet = true
	}

	if hasSheet && defaultSheet != "" {
		_ = report.DeleteSheet(defaultSheet)
	}
	if cfg.Output == "" {
		cfg.Output = "compare_result.xlsx"
	}
	if err := report.SaveAs(cfg.Output); err != nil {
		log.Fatal(err)
	}
	log.Printf("done, report saved to %s", cfg.Output)
}

func loadConfig(path string) (Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return Config{}, err
	}
	var cfg Config
	if err := yaml.Unmarshal(b, &cfg); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func (c Config) validate() error {
	if c.Source.Driver == "" || c.Source.DSN == "" {
		return errors.New("source.driver and source.dsn are required")
	}
	if c.Target.Driver == "" || c.Target.DSN == "" {
		return errors.New("target.driver and target.dsn are required")
	}
	if len(c.Tables) == 0 {
		return errors.New("tables are required")
	}
	for _, table := range c.Tables {
		table.normalize()
		if table.Name == "" {
			return errors.New("table.name is required")
		}
		if table.PrimaryKey == "" {
			return fmt.Errorf("table %s primary_key is required", table.Name)
		}
		if len(table.PrimaryKeys) > 1 {
			return fmt.Errorf("table %s only supports single primary_key now", table.Name)
		}
	}
	return nil
}

func (t *TableConfig) normalize() {
	if t.PrimaryKey == "" && len(t.PrimaryKeys) > 0 {
		t.PrimaryKey = t.PrimaryKeys[0]
	}
	if t.BatchSize <= 0 {
		t.BatchSize = defaultBatchSize
	}
}

func compareTableStreaming(file *excelize.File, source, target *sql.DB, sourceDriver, targetDriver string, table TableConfig, onlyDiff bool) (CompareStats, error) {
	fields, err := resolveFields(source, sourceDriver, table)
	if err != nil {
		return CompareStats{}, err
	}
	compareFields := withoutPK(fields, table.PrimaryKey)

	sheet := table.Sheet
	if sheet == "" {
		sheet = table.Name
	}
	writer, err := newSheetWriter(file, safeSheetName(sheet), table.PrimaryKey, compareFields)
	if err != nil {
		return CompareStats{}, err
	}

	sourceTotal, _ := countRows(source, sourceDriver, table)
	targetTotal, _ := countRows(target, targetDriver, table)
	stats := CompareStats{}

	if err := scanSourceAndCompare(writer, source, target, sourceDriver, targetDriver, table, fields, compareFields, onlyDiff, sourceTotal, &stats); err != nil {
		return stats, err
	}
	if err := scanTargetMissingSource(writer, target, source, targetDriver, sourceDriver, table, fields, compareFields, targetTotal, &stats); err != nil {
		return stats, err
	}
	if err := writer.Flush(); err != nil {
		return stats, err
	}
	return stats, nil
}

func scanSourceAndCompare(writer *SheetWriter, source, target *sql.DB, sourceDriver, targetDriver string, table TableConfig, fields, compareFields []string, onlyDiff bool, total int64, stats *CompareStats) error {
	var lastPK any
	for {
		batch, err := fetchBatch(source, sourceDriver, table, fields, lastPK)
		if err != nil {
			return fmt.Errorf("load source batch: %w", err)
		}
		if len(batch) == 0 {
			return nil
		}
		targetRows, err := fetchRowsByPK(target, targetDriver, table, fields, batchPKs(batch))
		if err != nil {
			return fmt.Errorf("load target batch: %w", err)
		}

		for _, sourceRow := range batch {
			pkValue := sourceRow.Values[table.PrimaryKey]
			targetRow, exists := targetRows[pkValue]
			if !exists {
				stats.MissingTarget++
				stats.DiffRecords++
				if err := writer.WritePair(sourceRow.Values, emptyRow(fields, table.PrimaryKey, pkValue), compareFields, statusMissTarget, nil); err != nil {
					return err
				}
				stats.WrittenRows += 2
				continue
			}

			diffFields := findDiffFields(sourceRow.Values, targetRow.Values, compareFields)
			if len(diffFields) > 0 {
				stats.DiffRecords++
			}
			if onlyDiff && len(diffFields) == 0 {
				continue
			}
			status := statusSame
			if len(diffFields) > 0 {
				status = statusDifferent
			}
			if err := writer.WritePair(sourceRow.Values, targetRow.Values, compareFields, status, diffFields); err != nil {
				return err
			}
			stats.WrittenRows += 2
		}

		stats.SourceScanned += int64(len(batch))
		lastPK = batch[len(batch)-1].RawPK
		logBatchProgress(table.Name, "源库扫描", stats.SourceScanned, total, stats.DiffRecords, lastPK)
	}
}

func scanTargetMissingSource(writer *SheetWriter, target, source *sql.DB, targetDriver, sourceDriver string, table TableConfig, fields, compareFields []string, total int64, stats *CompareStats) error {
	var lastPK any
	for {
		batch, err := fetchBatch(target, targetDriver, table, fields, lastPK)
		if err != nil {
			return fmt.Errorf("load target reverse batch: %w", err)
		}
		if len(batch) == 0 {
			return nil
		}
		sourceRows, err := fetchRowsByPK(source, sourceDriver, table, fields, batchPKs(batch))
		if err != nil {
			return fmt.Errorf("load source reverse batch: %w", err)
		}
		for _, targetRow := range batch {
			pkValue := targetRow.Values[table.PrimaryKey]
			if _, exists := sourceRows[pkValue]; exists {
				continue
			}
			stats.MissingSource++
			stats.DiffRecords++
			if err := writer.WritePair(emptyRow(fields, table.PrimaryKey, pkValue), targetRow.Values, compareFields, statusMissSource, nil); err != nil {
				return err
			}
			stats.WrittenRows += 2
		}

		stats.TargetScanned += int64(len(batch))
		lastPK = batch[len(batch)-1].RawPK
		logBatchProgress(table.Name, "反向检查", stats.TargetScanned, total, stats.DiffRecords, lastPK)
	}
}

func resolveFields(db *sql.DB, driver string, table TableConfig) ([]string, error) {
	if len(table.IncludeFields) > 0 {
		return mergePK(table.PrimaryKey, table.IncludeFields), nil
	}

	query := columnQuery(driver)
	rows, err := db.Query(query, table.Name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	excludes := toSet(table.ExcludeFields)
	fields := make([]string, 0)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		if !excludes[name] {
			fields = append(fields, name)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(fields) == 0 {
		return nil, fmt.Errorf("no fields found for table %s", table.Name)
	}
	return mergePK(table.PrimaryKey, fields), nil
}

func columnQuery(driver string) string {
	switch driver {
	case "mysql":
		return `SELECT COLUMN_NAME FROM INFORMATION_SCHEMA.COLUMNS WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ? ORDER BY ORDINAL_POSITION`
	case "postgres":
		return `SELECT column_name FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = $1 ORDER BY ordinal_position`
	case "sqlserver":
		return `SELECT COLUMN_NAME FROM INFORMATION_SCHEMA.COLUMNS WHERE TABLE_NAME = @p1 ORDER BY ORDINAL_POSITION`
	default:
		return `SELECT COLUMN_NAME FROM INFORMATION_SCHEMA.COLUMNS WHERE TABLE_NAME = ? ORDER BY ORDINAL_POSITION`
	}
}

func countRows(db *sql.DB, driver string, table TableConfig) (int64, error) {
	var b strings.Builder
	b.WriteString("SELECT COUNT(1) FROM ")
	b.WriteString(quoteIdent(driver, table.Name))
	appendWhere(&b, table.Where, "")

	var total int64
	if err := db.QueryRow(b.String()).Scan(&total); err != nil {
		return 0, err
	}
	return total, nil
}

func fetchBatch(db *sql.DB, driver string, table TableConfig, fields []string, lastPK any) ([]DataRow, error) {
	query, args := buildBatchSQL(driver, table, fields, lastPK)
	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanRows(rows, fields, table.PrimaryKey)
}

func fetchRowsByPK(db *sql.DB, driver string, table TableConfig, fields []string, pks []any) (map[string]DataRow, error) {
	result := make(map[string]DataRow, len(pks))
	if len(pks) == 0 {
		return result, nil
	}
	query, args := buildPKLookupSQL(driver, table, fields, pks)
	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	loaded, err := scanRows(rows, fields, table.PrimaryKey)
	if err != nil {
		return nil, err
	}
	for _, row := range loaded {
		result[row.Values[table.PrimaryKey]] = row
	}
	return result, nil
}

func scanRows(rows *sql.Rows, fields []string, primaryKey string) ([]DataRow, error) {
	result := make([]DataRow, 0)
	for rows.Next() {
		raw := make([]any, len(fields))
		scanArgs := make([]any, len(fields))
		for i := range raw {
			scanArgs[i] = &raw[i]
		}
		if err := rows.Scan(scanArgs...); err != nil {
			return nil, err
		}
		row := DataRow{Values: make(map[string]string, len(fields))}
		for i, field := range fields {
			row.Values[field] = normalizeValue(raw[i])
			if field == primaryKey {
				row.RawPK = raw[i]
			}
		}
		result = append(result, row)
	}
	return result, rows.Err()
}

func buildBatchSQL(driver string, table TableConfig, fields []string, lastPK any) (string, []any) {
	var args []any
	var b strings.Builder
	b.WriteString("SELECT ")
	if driver == "sqlserver" {
		b.WriteString(fmt.Sprintf("TOP %d ", table.BatchSize))
	}
	b.WriteString(joinQuoted(driver, fields))
	b.WriteString(" FROM ")
	b.WriteString(quoteIdent(driver, table.Name))

	conditions := make([]string, 0, 2)
	if strings.TrimSpace(table.Where) != "" {
		conditions = append(conditions, "("+table.Where+")")
	}
	if lastPK != nil {
		args = append(args, lastPK)
		conditions = append(conditions, fmt.Sprintf("%s > %s", quoteIdent(driver, table.PrimaryKey), placeholder(driver, len(args))))
	}
	if len(conditions) > 0 {
		b.WriteString(" WHERE ")
		b.WriteString(strings.Join(conditions, " AND "))
	}
	b.WriteString(" ORDER BY ")
	b.WriteString(quoteIdent(driver, table.PrimaryKey))
	if driver != "sqlserver" {
		b.WriteString(fmt.Sprintf(" LIMIT %d", table.BatchSize))
	}
	return b.String(), args
}

func buildPKLookupSQL(driver string, table TableConfig, fields []string, pks []any) (string, []any) {
	args := append([]any(nil), pks...)
	holders := make([]string, 0, len(args))
	for i := range args {
		holders = append(holders, placeholder(driver, i+1))
	}

	var b strings.Builder
	b.WriteString("SELECT ")
	b.WriteString(joinQuoted(driver, fields))
	b.WriteString(" FROM ")
	b.WriteString(quoteIdent(driver, table.Name))

	conditions := make([]string, 0, 2)
	if strings.TrimSpace(table.Where) != "" {
		conditions = append(conditions, "("+table.Where+")")
	}
	conditions = append(conditions, fmt.Sprintf("%s IN (%s)", quoteIdent(driver, table.PrimaryKey), strings.Join(holders, ", ")))
	b.WriteString(" WHERE ")
	b.WriteString(strings.Join(conditions, " AND "))
	return b.String(), args
}

func appendWhere(b *strings.Builder, where string, prefix string) {
	if strings.TrimSpace(where) == "" {
		return
	}
	b.WriteString(" WHERE ")
	b.WriteString(prefix)
	b.WriteString("(")
	b.WriteString(where)
	b.WriteString(")")
}

func placeholder(driver string, index int) string {
	switch driver {
	case "postgres":
		return fmt.Sprintf("$%d", index)
	case "sqlserver":
		return fmt.Sprintf("@p%d", index)
	default:
		return "?"
	}
}

func joinQuoted(driver string, fields []string) string {
	quoted := make([]string, 0, len(fields))
	for _, field := range fields {
		quoted = append(quoted, quoteIdent(driver, field))
	}
	return strings.Join(quoted, ", ")
}

func quoteIdent(driver, ident string) string {
	parts := strings.Split(ident, ".")
	for i, part := range parts {
		part = strings.TrimSpace(part)
		switch driver {
		case "mysql":
			parts[i] = "`" + strings.ReplaceAll(part, "`", "``") + "`"
		case "sqlserver":
			parts[i] = "[" + strings.ReplaceAll(part, "]", "]]") + "]"
		default:
			parts[i] = `"` + strings.ReplaceAll(part, `"`, `""`) + `"`
		}
	}
	return strings.Join(parts, ".")
}

func newSheetWriter(file *excelize.File, sheet, primaryKey string, compareFields []string) (*SheetWriter, error) {
	if _, err := file.NewSheet(sheet); err != nil {
		return nil, err
	}
	headerStyle, _ := file.NewStyle(&excelize.Style{
		Font: &excelize.Font{Bold: true, Color: "FFFFFF"},
		Fill: excelize.Fill{Type: "pattern", Color: []string{"4472C4"}, Pattern: 1},
	})
	diffStyle, _ := file.NewStyle(&excelize.Style{
		Font: &excelize.Font{Color: "C00000"},
		Fill: excelize.Fill{Type: "pattern", Color: []string{"FFC7CE"}, Pattern: 1},
	})
	missingStyle, _ := file.NewStyle(&excelize.Style{
		Font: &excelize.Font{Color: "9C6500"},
		Fill: excelize.Fill{Type: "pattern", Color: []string{"FFEB9C"}, Pattern: 1},
	})

	stream, err := file.NewStreamWriter(sheet)
	if err != nil {
		return nil, err
	}
	headers := append([]string{"数据来源", primaryKey}, compareFields...)
	headers = append(headers, "比对结果")
	headerCells := make([]any, 0, len(headers))
	for _, header := range headers {
		headerCells = append(headerCells, excelize.Cell{StyleID: headerStyle, Value: header})
	}
	if err := stream.SetRow("A1", headerCells); err != nil {
		return nil, err
	}
	for i := range headers {
		col, _ := excelize.ColumnNumberToName(i + 1)
		width := 18.0
		if i >= 2 {
			width = 24.0
		}
		_ = stream.SetColWidth(i+1, i+1, width)
		_ = file.SetColWidth(sheet, col, col, width)
	}

	return &SheetWriter{
		file:         file,
		stream:       stream,
		sheet:        sheet,
		headers:      headers,
		rowIndex:     2,
		diffStyle:    diffStyle,
		missingStyle: missingStyle,
	}, nil
}

func (w *SheetWriter) WritePair(sourceRow, targetRow map[string]string, compareFields []string, status string, diffFields []string) error {
	diffSet := toSet(diffFields)
	if err := w.writeOne(sourceName, sourceRow, compareFields, status, diffSet); err != nil {
		return err
	}
	return w.writeOne(targetName, targetRow, compareFields, status, diffSet)
}

func (w *SheetWriter) writeOne(dbName string, row map[string]string, compareFields []string, status string, diffSet map[string]bool) error {
	cells := make([]any, 0, len(w.headers))
	styleID := 0
	if status == statusMissSource || status == statusMissTarget {
		styleID = w.missingStyle
	}
	cells = append(cells, excelize.Cell{StyleID: styleID, Value: dbName})
	cells = append(cells, excelize.Cell{StyleID: styleID, Value: row[w.headers[1]]})
	for _, field := range compareFields {
		fieldStyle := styleID
		if diffSet[field] {
			fieldStyle = w.diffStyle
		}
		cells = append(cells, excelize.Cell{StyleID: fieldStyle, Value: row[field]})
	}
	cells = append(cells, excelize.Cell{StyleID: styleID, Value: status})
	cell, _ := excelize.CoordinatesToCellName(1, w.rowIndex)
	if err := w.stream.SetRow(cell, cells); err != nil {
		return err
	}
	w.rowIndex++
	return nil
}

func (w *SheetWriter) Flush() error {
	if err := w.stream.Flush(); err != nil {
		return err
	}
	lastCol, _ := excelize.ColumnNumberToName(len(w.headers))
	_ = w.file.SetPanes(w.sheet, &excelize.Panes{
		Freeze:      true,
		YSplit:      1,
		TopLeftCell: "A2",
		ActivePane:  "bottomLeft",
	})
	_ = w.file.AutoFilter(w.sheet, fmt.Sprintf("A1:%s1", lastCol), nil)
	return nil
}

func findDiffFields(sourceRow, targetRow map[string]string, fields []string) []string {
	diffs := make([]string, 0)
	for _, field := range fields {
		if sourceRow[field] != targetRow[field] {
			diffs = append(diffs, field)
		}
	}
	return diffs
}

func batchPKs(rows []DataRow) []any {
	pks := make([]any, 0, len(rows))
	for _, row := range rows {
		pks = append(pks, row.RawPK)
	}
	return pks
}

func emptyRow(fields []string, primaryKey, pkValue string) map[string]string {
	row := make(map[string]string, len(fields))
	for _, field := range fields {
		row[field] = ""
	}
	row[primaryKey] = pkValue
	return row
}

func logBatchProgress(tableName, stage string, done, total, diffRecords int64, lastPK any) {
	if total > 0 {
		log.Printf("[%s] %s完成 %d/%d 行，%.2f%%，累计差异记录 %d 条，最后主键=%s",
			tableName, stage, done, total, float64(done)*100/float64(total), diffRecords, normalizeValue(lastPK))
		return
	}
	log.Printf("[%s] %s完成 %d 行，累计差异记录 %d 条，最后主键=%s",
		tableName, stage, done, diffRecords, normalizeValue(lastPK))
}

func mergePK(primaryKey string, fields []string) []string {
	seen := map[string]bool{primaryKey: true}
	result := []string{primaryKey}
	for _, field := range fields {
		if !seen[field] {
			seen[field] = true
			result = append(result, field)
		}
	}
	return result
}

func withoutPK(fields []string, primaryKey string) []string {
	result := make([]string, 0, len(fields))
	for _, field := range fields {
		if field != primaryKey {
			result = append(result, field)
		}
	}
	return result
}

func toSet(values []string) map[string]bool {
	set := make(map[string]bool, len(values))
	for _, value := range values {
		set[value] = true
	}
	return set
}

func normalizeValue(value any) string {
	switch v := value.(type) {
	case nil:
		return "<NULL>"
	case []byte:
		return strings.TrimSpace(string(v))
	case time.Time:
		return v.Format("2006-01-02 15:04:05.999999999")
	case string:
		return strings.TrimSpace(v)
	default:
		return strings.TrimSpace(fmt.Sprint(v))
	}
}

func safeSheetName(name string) string {
	replacer := strings.NewReplacer("[", "_", "]", "_", "*", "_", "?", "_", "/", "_", "\\", "_", ":", "_")
	name = replacer.Replace(name)
	name = strings.TrimSpace(name)
	if name == "" {
		return "Sheet"
	}
	runes := []rune(name)
	if len(runes) > 31 {
		return string(runes[:31])
	}
	return name
}
