package lab

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
)

var errType = errors.New("no values are known for the type")

type column struct {
	name      string
	kind      string
	full      string
	extra     string
	length    int64
	precision int
	scale     int
	nullable  bool
}

// number is the source of a value: an expression that is another whole number in each row.
type number struct {
	n    string
	salt string
	// unique says that two rows may not get the same value.
	unique bool
	// ordered says that the values go up with the rows, as in a primary key that counts.
	ordered bool
}

const (
	digitsOfNoise = 9
	fractions     = 4
	hashLength    = 128
	shortHash     = 12
	bitsOfNoise   = 31
	dates         = 7000
	seconds       = 300000000
	secondsOfDay  = 86400
	years         = 100
	firstYear     = 1970
	fixedBytes    = 8
	prime         = 2147483647
	multiplier    = 48271
	decimalBase   = 10
)

func (n number) noise() string {
	return "CRC32(CONCAT(" + n.n + ", '" + strings.NewReplacer("'", "", "\\", "").Replace(n.salt) + "'))"
}

// whole is a number from 0 up to the limit, not included.
func (n number) whole(limit int64) string {
	switch {
	case n.ordered:
		return fmt.Sprintf("(%s MOD %d)", n.n, limit)
	case n.unique && limit > prime:
		return fmt.Sprintf("((%s * %d) MOD %d)", n.n, multiplier, prime)
	case n.unique:
		return fmt.Sprintf("(%s MOD %d)", n.n, limit)
	default:
		return fmt.Sprintf("(%s MOD %d)", n.noise(), limit)
	}
}

func (n number) text(length int64) string {
	hash := "SHA2(CONCAT(" + n.n + ", '" + strings.NewReplacer("'", "", "\\", "").Replace(n.salt) + "'), 512)"

	switch {
	case n.unique && length < shortHash:
		return fmt.Sprintf("LEFT(CONV(%s, 10, 36), %d)", n.n, length)
	case length <= hashLength:
		return fmt.Sprintf("LEFT(%s, %d)", hash, length)
	default:
		return fmt.Sprintf("RPAD(%s, %d, %s)", hash, length, hash)
	}
}

func (c *column) isText() bool {
	return slices.Contains([]string{
		"char", "varchar", "binary", "varbinary", "tinytext", "text", "mediumtext", "longtext",
		"tinyblob", "blob", "mediumblob", "longblob", kindJSON,
	}, c.kind)
}

const (
	tiny       = 1
	small      = 2
	medium     = 3
	normal     = 4
	bitsOfByte = 8

	kindInteger = "bigint"
	kindJSON    = "json"
	kindEnum    = "enum"
	kindDecimal = "decimal"
)

func (c *column) bytes() int64 {
	switch c.kind {
	case "tinyint", "year", kindEnum, "bit":
		return tiny
	case "smallint":
		return small
	case "mediumint", "date", "time":
		return medium
	case "int", "float", "timestamp":
		return normal
	default:
		return fixedBytes
	}
}

func (c *column) unsigned() bool { return strings.Contains(c.full, "unsigned") }

// ceiling is one more than the largest whole number that the type takes.
func (c *column) ceiling() (int64, bool) {
	if !slices.Contains([]string{"tinyint", "smallint", "mediumint", "int", kindInteger}, c.kind) {
		return 0, false
	}

	if c.kind == kindInteger {
		return math.MaxInt64, true
	}

	bits := c.bytes() * bitsOfByte
	if !c.unsigned() {
		bits--
	}

	return 1 << bits, true
}

// value returns an expression for the column.
func (c *column) value(from number, length int64) (string, error) {
	if limit, whole := c.ceiling(); whole {
		return from.whole(limit), nil
	}

	if c.isText() && c.kind != kindJSON {
		return from.text(length), nil
	}

	switch c.kind {
	case kindJSON:
		return "JSON_OBJECT('k', " + from.text(length) + ")", nil
	case kindDecimal:
		return c.decimal(from), nil
	case "float", "double":
		return "(" + from.whole(1<<bitsOfNoise) + " / 100)", nil
	case kindEnum:
		return "(1 + " + from.whole(int64(len(c.choices()))) + ")", nil
	case "set":
		return "1", nil
	case "bit":
		return from.whole(1 << min(max(c.precision, 1), bitsOfNoise)), nil
	}

	return c.other(from)
}

func (c *column) other(from number) (string, error) {
	switch c.kind {
	case "date":
		return "DATE_ADD('2005-01-01', INTERVAL " + from.whole(dates) + " DAY)", nil
	case "datetime", "timestamp":
		return "DATE_ADD('2015-01-01 03:00:00', INTERVAL " + from.whole(seconds) + " SECOND)", nil
	case "time":
		return "SEC_TO_TIME(" + from.whole(secondsOfDay) + ")", nil
	case "year":
		return fmt.Sprintf("(%d + %s)", firstYear, from.whole(years)), nil
	case "uuid":
		return "UUID()", nil
	case "inet4":
		return "INET_NTOA(" + from.noise() + ")", nil
	case "inet6":
		return "CONCAT('::', INET_NTOA(" + from.noise() + "))", nil
	}

	if shape, known := c.geometry(); known {
		return shape, nil
	}

	if c.nullable {
		return "NULL", nil
	}

	return "", fmt.Errorf("%w %s of %s", errType, c.full, c.name)
}

func (c *column) geometry() (string, bool) {
	text := map[string]string{
		"point": "POINT(1 1)", "geometry": "POINT(1 1)", "linestring": "LINESTRING(0 0,1 1)", "polygon": "POLYGON((0 0,0 1,1 1,0 0))",
		"multipoint": "MULTIPOINT(0 0,1 1)", "multilinestring": "MULTILINESTRING((0 0,1 1))", "multipolygon": "MULTIPOLYGON(((0 0,0 1,1 1,0 0)))",
		"geomcollection": "GEOMETRYCOLLECTION(POINT(1 1))", "geometrycollection": "GEOMETRYCOLLECTION(POINT(1 1))",
	}[c.kind]

	return "ST_GeomFromText('" + text + "')", text != ""
}

func (c *column) decimal(from number) string {
	whole := min(c.precision-c.scale, digitsOfNoise)
	parts := min(c.scale, fractions)
	fraction := fmt.Sprintf("(%s MOD %d) / %d", from.noise(), power(parts), power(parts))

	if whole == 0 {
		return "(" + fraction + ")"
	}

	return "(" + from.whole(power(whole)) + " + " + fraction + ")"
}

func power(exponent int) int64 {
	result := int64(1)
	for range exponent {
		result *= decimalBase
	}

	return result
}

func (c *column) choices() []string {
	return regexp.MustCompile(`'(?:[^']|'')*'`).FindAllString(c.full, -1)
}

// narrows reports whether the new type can refuse a value that the old one held.
func (c *column) narrows(after *column) bool {
	_, whole := c.ceiling()
	_, wholeAfter := after.ceiling()

	switch {
	case c.full == after.full:
		return false
	case whole && wholeAfter:
		return c.narrowsWhole(after)
	case c.isText() && after.isText():
		return c.narrowsText(after)
	case c.kind != after.kind:
		return true
	case c.kind == kindDecimal:
		return c.narrowsDecimal(after)
	default:
		return c.kind != kindEnum || c.narrowsChoices(after)
	}
}

func (c *column) narrowsWhole(after *column) bool {
	limit, _ := c.ceiling()
	limitAfter, _ := after.ceiling()

	return limitAfter < limit || !c.unsigned() && after.unsigned()
}

func (c *column) narrowsText(after *column) bool {
	return after.length < c.length || after.kind == kindJSON && c.kind != kindJSON
}

func (c *column) narrowsDecimal(after *column) bool {
	return after.scale < c.scale || after.precision-after.scale < c.precision-c.scale
}

func (c *column) narrowsChoices(after *column) bool {
	before, now := c.choices(), after.choices()

	return len(now) < len(before) || !slices.Equal(before, now[:len(before)])
}

// fitting narrows a column to values that the new type of it takes as well.
func (c *column) fitting(after *column, length int64) (narrower column, fits int64) {
	switch {
	case c.kind == kindDecimal && after.kind == kindDecimal:
		narrower = *c
		narrower.precision = min(c.precision-c.scale, after.precision-after.scale) + c.scale

		return narrower, length
	case c.isText() && after.isText() && after.kind != kindJSON:
		return *c, min(length, after.length)
	case c.isText(), c.holdsMore(after):
		return *after, length
	default:
		return *c, length
	}
}

// holdsMore reports whether only the values of the new type are sure to fit both.
func (c *column) holdsMore(after *column) bool {
	limit, whole := c.ceiling()
	limitAfter, wholeAfter := after.ceiling()

	if whole {
		return after.kind == kindEnum || wholeAfter && limitAfter < limit
	}

	return c.kind == kindEnum && after.kind == kindEnum && len(after.choices()) < len(c.choices())
}

// Rows says how many rows a table of this many bytes has.
func Rows(bytes, rowBytes int64) int64 {
	return max(fewestRows, bytes/max(rowBytes, 1))
}
