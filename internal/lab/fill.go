package lab

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/umpty/lockcost/internal/sqltext"
)

const (
	batch       = 20000
	fewestRows  = 64
	plainText   = 24
	longText    = 120
	overhead    = 20
	largestText = 60000
	emptyRounds = 3
)

// ErrRows says that no rows could be made for a table.
var ErrRows = errors.New("no rows could be made for this table")

// Shape is what has to be known of a table to make rows that it takes.
type Shape struct {
	columns []column
	// unique holds the columns of all unique indexes, primary the one of a primary key of one column.
	unique  []string
	primary string
	indexes []index
	// parents tells for a column which column of which table it refers to.
	parents map[string]parent
}

// index is a unique index over columns that can hold the same value twice.
type index struct {
	name    string
	columns string
	filled  string
	// parts are the columns that are in it as a whole. An index over a part of a column has one that cannot be named.
	parts []string
}

type parent struct {
	constraint string
	table      sqltext.Name
	column     string
}

// Shape reads what a table looks like now.
func (l *Lab) Shape(ctx context.Context, name sqltext.Name) (*Shape, error) {
	shape := &Shape{parents: map[string]parent{}}

	rows, err := l.pool.QueryContext(ctx, `SELECT column_name, data_type, column_type, COALESCE(character_maximum_length, 0),
		COALESCE(numeric_precision, 0), COALESCE(numeric_scale, 0), is_nullable = 'YES', extra
		FROM information_schema.columns WHERE table_schema = ? AND table_name = ? ORDER BY ordinal_position`, name.Schema, name.Table)
	if err != nil {
		return nil, fmt.Errorf("read the columns of %s: %w", name, err)
	}

	defer rows.Close() //nolint:errcheck // rows.Err tells what matters

	for rows.Next() {
		var read column
		if err := rows.Scan(&read.name, &read.kind, &read.full, &read.length, &read.precision, &read.scale, &read.nullable, &read.extra); err != nil {
			return nil, fmt.Errorf("read the columns of %s: %w", name, err)
		}

		read.kind, read.extra = strings.ToLower(read.kind), strings.ToUpper(read.extra)
		shape.columns = append(shape.columns, read)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read the columns of %s: %w", name, err)
	}

	if err := l.references(ctx, name, shape); err != nil {
		return nil, err
	}

	return shape, l.json(ctx, name, shape)
}

func (l *Lab) references(ctx context.Context, name sqltext.Name, shape *Shape) error {
	if err := l.indexes(ctx, name, shape); err != nil {
		return err
	}

	rows, err := l.pool.QueryContext(ctx, `SELECT constraint_name, column_name, referenced_table_schema, referenced_table_name, referenced_column_name
		FROM information_schema.key_column_usage
		WHERE table_schema = ? AND table_name = ? AND referenced_table_name IS NOT NULL`, name.Schema, name.Table)
	if err != nil {
		return fmt.Errorf("read the keys of %s: %w", name, err)
	}

	defer rows.Close() //nolint:errcheck // rows.Err tells what matters

	for rows.Next() {
		var (
			child string
			found parent
		)

		if err := rows.Scan(&found.constraint, &child, &found.table.Schema, &found.table.Table, &found.column); err != nil {
			return fmt.Errorf("read the keys of %s: %w", name, err)
		}

		if _, taken := shape.parents[child]; !taken {
			shape.parents[child] = found
		}
	}

	return rows.Err() //nolint:wrapcheck // the query names the table
}

func (l *Lab) indexes(ctx context.Context, name sqltext.Name, shape *Shape) error {
	rows, err := l.pool.QueryContext(ctx, `SELECT index_name, COALESCE(column_name, ''), COALESCE(sub_part, 0) FROM information_schema.statistics
		WHERE table_schema = ? AND table_name = ? AND non_unique = 0 ORDER BY index_name, seq_in_index`, name.Schema, name.Table)
	if err != nil {
		return fmt.Errorf("read the indexes of %s: %w", name, err)
	}

	defer rows.Close() //nolint:errcheck // rows.Err tells what matters

	var primary []string

	for rows.Next() {
		var (
			key, part string
			prefix    int
		)

		if err := rows.Scan(&key, &part, &prefix); err != nil {
			return fmt.Errorf("read the indexes of %s: %w", name, err)
		}

		shape.unique = append(shape.unique, part)

		if key == "PRIMARY" {
			primary = append(primary, part)
		}

		shape.index(key, part, prefix)
	}

	if len(primary) == 1 {
		shape.primary = primary[0]
	}

	return rows.Err() //nolint:wrapcheck // the query names the table
}

func (s *Shape) index(key, part string, prefix int) {
	// An index over an expression has no column to name.
	if part == "" {
		part = "an expression"
	}

	quoted := sqltext.Quote(part)
	filled := quoted + " IS NOT NULL"

	if prefix > 0 {
		quoted = fmt.Sprintf("LEFT(%s, %d)", quoted, prefix)
		part = ""
	}

	if last := len(s.indexes) - 1; last >= 0 && s.indexes[last].name == key {
		s.indexes[last].columns += ", " + quoted
		s.indexes[last].filled += " AND " + filled
		s.indexes[last].parts = append(s.indexes[last].parts, part)

		return
	}

	s.indexes = append(s.indexes, index{name: key, columns: quoted, filled: filled, parts: []string{part}})
}

// json marks the columns that MariaDB stores as text and checks as JSON.
func (l *Lab) json(ctx context.Context, name sqltext.Name, shape *Shape) error {
	if !l.Dialect.MariaDB {
		return nil
	}

	var ignored, create string
	if err := l.pool.QueryRowContext(ctx, "SHOW CREATE TABLE "+name.String()).Scan(&ignored, &create); err != nil {
		return fmt.Errorf("read the definition of %s: %w", name, err)
	}

	for i, read := range shape.columns {
		if strings.Contains(create, "json_valid("+sqltext.Quote(read.name)+")") {
			shape.columns[i].kind = kindJSON
		}
	}

	return nil
}

// Filling says how many rows a table gets, and of how many bytes.
type Filling struct {
	Table sqltext.Name
	Rows  int64
	// RowBytes is the average of production, or 0 when it is not known.
	RowBytes int64
	Shape    *Shape
	// After is what the table looks like when the statement went through. The rows fit both.
	After *Shape
	// Parents tells how many rows the other tables have, for foreign keys.
	Parents map[sqltext.Name]int64
	// Shapes are those of the parents.
	Shapes map[sqltext.Name]*Shape
	// Offset is where the numbers start that values are made from, so that they differ from those of other tables.
	Offset int64
	// Renamed tells the old names of columns by their new ones.
	Renamed map[string]string
}

// Fill makes rows and returns how many the table took.
func (l *Lab) Fill(ctx context.Context, filling *Filling) (int64, error) {
	if err := l.count(ctx, filling.Rows); err != nil {
		return 0, err
	}

	columns, values, err := filling.expressions()
	if err != nil {
		return 0, fmt.Errorf("%w: %s: %w", ErrRows, filling.Table, err)
	}

	insert := "INSERT IGNORE INTO " + filling.Table.String() + " (" + strings.Join(columns, ", ") + ") SELECT " +
		strings.Join(values, ", ") + " FROM " + helperSchema + ".numbers WHERE "

	var (
		made  int64
		empty int
	)

	for from := int64(0); from < filling.Rows && empty < emptyRounds; from += batch {
		result, err := l.admin.ExecContext(ctx, insert+fmt.Sprintf("n > %d AND n <= %d ORDER BY n", from, min(from+batch, filling.Rows)))
		if err != nil {
			return made, fmt.Errorf("%w: %s: %w", ErrRows, filling.Table, err)
		}

		added, err := result.RowsAffected()
		if err != nil {
			return made, fmt.Errorf("%w: %s: %w", ErrRows, filling.Table, err)
		}

		if added == 0 {
			empty++
		}

		made += added
	}

	if made == 0 && filling.Rows > 0 {
		return 0, fmt.Errorf("%w: %s refuses all of them, by a check or a unique key", ErrRows, filling.Table)
	}

	return made, nil
}

// Mirror gives a table the rows that another one has in one of its partitions, so that the two can be exchanged.
func (l *Lab) Mirror(ctx context.Context, table, from sqltext.Name, partition string) (int64, error) {
	rows := "INSERT INTO " + table.String() + " " + everything(from) + " PARTITION (" + sqltext.Quote(partition) + ")" //nolint:gosec // all names are quoted

	result, err := l.admin.ExecContext(ctx, rows)
	if err != nil {
		return 0, fmt.Errorf("%w: %s: %w", ErrRows, table, err)
	}

	return result.RowsAffected() //nolint:wrapcheck // it cannot fail with this driver
}

// count fills the table of numbers that rows are made from.
func (l *Lab) count(ctx context.Context, upTo int64) error {
	numbers := helperSchema + ".numbers"

	if l.numbered == 0 {
		err := l.own(ctx, "numbers", func() error {
			return each(ctx, l.admin, "CREATE TABLE "+numbers+" (n BIGINT PRIMARY KEY) ENGINE=InnoDB", "INSERT INTO "+numbers+" VALUES (1)")
		})
		if err != nil {
			return err
		}

		l.numbered = 1
	}

	for l.numbered < upTo {
		if err := each(ctx, l.admin, fmt.Sprintf("INSERT INTO %s SELECT n + %d FROM %s", numbers, l.numbered, numbers)); err != nil {
			return err
		}

		l.numbered *= 2
	}

	return nil
}

func (f *Filling) expressions() (columns, values []string, err error) {
	lengths := f.lengths()

	for _, read := range f.Shape.columns {
		if strings.Contains(read.extra, "GENERATED") && !strings.Contains(read.extra, "DEFAULT_GENERATED") || strings.Contains(read.extra, "INVISIBLE") {
			continue
		}

		value, err := f.expression(&read, lengths[read.name])
		if err != nil {
			return nil, nil, err
		}

		columns = append(columns, sqltext.Quote(read.name))
		values = append(values, value)
	}

	if len(columns) == 0 {
		return nil, nil, ErrRows
	}

	return columns, values, nil
}

func (f *Filling) expression(read *column, length int64) (string, error) {
	source := number{n: fmt.Sprintf("(n + %d)", f.Offset), salt: read.name, unique: f.unique(read.name), ordered: read.name == f.Shape.primary}

	if value, ok, err := f.reference(read, source); ok {
		return value, err
	}

	if f.After != nil {
		if at := slices.IndexFunc(f.After.columns, func(c column) bool { return strings.EqualFold(before(f.Renamed, c.name), read.name) }); at >= 0 {
			fitted, fits := read.fitting(&f.After.columns[at], length)

			return fitted.value(source, fits)
		}
	}

	return read.value(source, length)
}

// reference makes a value that a row of the parent has, when the column holds a foreign key.
func (f *Filling) reference(read *column, source number) (value string, ok bool, err error) {
	found, refers := f.Shape.parents[read.name]
	if !refers && f.After != nil {
		found, refers = f.After.parents[read.name]
	}

	if shape := f.Shapes[found.table]; refers && shape != nil && found.table != f.Table {
		rows := max(f.Parents[found.table], 1)
		pick := fmt.Sprintf("(1 + CRC32(CONCAT(n, '%s')) MOD %d)", strings.ReplaceAll(found.constraint, "'", ""), rows)

		// The last parent has one child only, so that it can be deleted next to a statement without much work.
		if rows > 1 {
			pick = fmt.Sprintf("IF(n = 1, %d, (1 + CRC32(CONCAT(n, '%s')) MOD %d))", rows, strings.ReplaceAll(found.constraint, "'", ""), rows-1)
		}

		if source.unique {
			pick = fmt.Sprintf("(1 + (n - 1) MOD %d)", rows)
		}

		if at := slices.IndexFunc(shape.columns, func(c column) bool { return strings.EqualFold(c.name, found.column) }); at >= 0 {
			target := &Filling{Table: found.table, Shape: shape, Shapes: map[sqltext.Name]*Shape{}}
			referred := shape.columns[at]

			value, err = referred.value(number{n: pick, salt: referred.name, unique: target.unique(referred.name), ordered: referred.name == shape.primary},
				target.lengths()[referred.name])

			return value, true, err
		}
	}

	return "", false, nil
}

// before returns the name that a column had before the change.
func before(renamed map[string]string, name string) string {
	if old, known := renamed[strings.ToLower(name)]; known {
		return old
	}

	return name
}

func (f *Filling) unique(name string) bool {
	return slices.Contains(f.Shape.unique, name) || f.After != nil && slices.Contains(f.After.unique, name)
}

// lengths spreads the bytes of a row over the columns that can be of any length.
func (f *Filling) lengths() map[string]int64 {
	lengths := map[string]int64{}
	left := f.RowBytes - overhead

	var open []column

	for _, read := range f.Shape.columns {
		if read.isText() {
			open = append(open, read)
		} else {
			left -= read.bytes()
		}
	}

	slices.SortFunc(open, func(a, b column) int { return int(min(a.length, largestText) - min(b.length, largestText)) })

	for i, read := range open {
		share := left / int64(len(open)-i)

		if f.RowBytes == 0 {
			share = plainText
			if read.length > largestText {
				share = longText
			}
		}

		length := max(1, min(share, read.length, largestText))
		lengths[read.name] = length
		left -= length
	}

	return lengths
}

// Size returns how many bytes the tables take on disk.
func (l *Lab) Size(ctx context.Context, name sqltext.Name) (int64, error) {
	view := "innodb_sys_tablespaces"
	if !l.Dialect.MariaDB && l.Dialect.Version >= eight {
		view = "innodb_tablespaces"
	}

	rows, err := l.pool.QueryContext(ctx, "SELECT name, file_size FROM information_schema."+view)
	if err != nil {
		return 0, fmt.Errorf("read the size of %s: %w", name, err)
	}

	defer rows.Close() //nolint:errcheck // rows.Err tells what matters

	var total int64

	for pattern := name.FileName(); rows.Next(); {
		var (
			file string
			size int64
		)

		if err := rows.Scan(&file, &size); err != nil {
			return 0, fmt.Errorf("read the size of %s: %w", name, err)
		}

		if pattern.MatchString(file) {
			total += size
		}
	}

	return total, rows.Err() //nolint:wrapcheck // the query names the table
}
