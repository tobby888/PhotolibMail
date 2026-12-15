package main

import (
	"bytes"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"net/mail"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/encoding/simplifiedchinese"
)

const (
	maxImportFileBytes     = 5 << 20
	maxImportXMLEntryBytes = 64 << 20
	maxImportRows          = 5000
	headerScanRows         = 20
)

var errUnsupportedSpreadsheet = errors.New("仅支持 .xlsx 或 .csv 文件；旧版 .xls 请在 Excel 中另存为 .xlsx 后再导入")

type importedRecipient struct {
	Name  string `json:"name"`
	Email string `json:"email"`
	Row   int    `json:"row"`
}

type importInvalidRow struct {
	Row    int    `json:"row"`
	Value  string `json:"value"`
	Reason string `json:"reason"`
}

type recipientImportResult struct {
	Sheet       string              `json:"sheet,omitempty"`
	NameColumn  string              `json:"nameColumn,omitempty"`
	EmailColumn string              `json:"emailColumn"`
	HeaderRow   int                 `json:"headerRow"`
	Recipients  []importedRecipient `json:"recipients"`
	Invalid     []importInvalidRow  `json:"invalid"`
	Duplicates  int                 `json:"duplicates"`
	Truncated   bool                `json:"truncated"`
}

// parseRecipientSpreadsheet reads an .xlsx or .csv file and extracts name/email pairs.
func parseRecipientSpreadsheet(fileName string, data []byte) (recipientImportResult, error) {
	lower := strings.ToLower(fileName)
	switch {
	case bytes.HasPrefix(data, []byte("PK\x03\x04")):
		sheets, err := readXLSXSheets(data)
		if err != nil {
			return recipientImportResult{}, err
		}
		// Use the first worksheet that contains a recognisable email column.
		var firstErr error
		for _, sh := range sheets {
			res, err := extractRecipientsFromRows(sh.rows)
			if err == nil {
				res.Sheet = sh.name
				return res, nil
			}
			if firstErr == nil {
				firstErr = err
			}
		}
		if firstErr == nil {
			firstErr = errors.New("Excel 文件中没有可读取的工作表")
		}
		return recipientImportResult{}, firstErr
	case bytes.HasPrefix(data, []byte{0xD0, 0xCF, 0x11, 0xE0}) || strings.HasSuffix(lower, ".xls"):
		return recipientImportResult{}, errUnsupportedSpreadsheet
	case strings.HasSuffix(lower, ".csv") || strings.HasSuffix(lower, ".txt"):
		rows, err := readCSVRows(data)
		if err != nil {
			return recipientImportResult{}, err
		}
		return extractRecipientsFromRows(rows)
	default:
		return recipientImportResult{}, errUnsupportedSpreadsheet
	}
}

func extractRecipientsFromRows(rows [][]string) (recipientImportResult, error) {
	res := recipientImportResult{Recipients: []importedRecipient{}, Invalid: []importInvalidRow{}}
	if len(rows) > maxImportRows+headerScanRows {
		rows = rows[:maxImportRows+headerScanRows]
		res.Truncated = true
	}
	headerIdx, nameCol, emailCol := detectHeader(rows)
	if emailCol < 0 {
		nameCol, emailCol = detectColumnsByContent(rows)
		headerIdx = -1
	}
	if emailCol < 0 {
		return res, errors.New("未在表格中找到邮箱列：请确保表头包含「邮箱」或「Email」，或某一列填写了邮箱地址")
	}
	if headerIdx >= 0 {
		res.HeaderRow = headerIdx + 1
		res.EmailColumn = cellAt(rows[headerIdx], emailCol)
		if nameCol >= 0 {
			res.NameColumn = cellAt(rows[headerIdx], nameCol)
		}
	}
	if res.EmailColumn == "" {
		res.EmailColumn = columnLetters(emailCol) + " 列"
	}
	if res.NameColumn == "" && nameCol >= 0 {
		res.NameColumn = columnLetters(nameCol) + " 列"
	}

	seen := make(map[string]bool)
	for i := headerIdx + 1; i < len(rows); i++ {
		row := rows[i]
		rawEmail := strings.TrimSpace(cellAt(row, emailCol))
		name := ""
		if nameCol >= 0 {
			name = clipString(cellAt(row, nameCol), 100)
		}
		if rawEmail == "" {
			if name != "" {
				res.Invalid = append(res.Invalid, importInvalidRow{Row: i + 1, Value: name, Reason: "缺少邮箱"})
			}
			continue
		}
		for _, token := range splitEmailCell(rawEmail) {
			email, embeddedName, ok := normalizeImportedEmail(token)
			if !ok {
				res.Invalid = append(res.Invalid, importInvalidRow{Row: i + 1, Value: clipString(token, 120), Reason: "邮箱格式不正确"})
				continue
			}
			key := strings.ToLower(email)
			if seen[key] {
				res.Duplicates++
				continue
			}
			if len(res.Recipients) >= maxImportRows {
				res.Truncated = true
				break
			}
			seen[key] = true
			n := name
			if n == "" {
				n = embeddedName
			}
			res.Recipients = append(res.Recipients, importedRecipient{Name: n, Email: email, Row: i + 1})
		}
	}
	if len(res.Invalid) > 200 {
		res.Invalid = res.Invalid[:200]
	}
	return res, nil
}

func cellAt(row []string, idx int) string {
	if idx < 0 || idx >= len(row) {
		return ""
	}
	return strings.TrimSpace(row[idx])
}

func normalizeHeader(v string) string {
	v = strings.ToLower(strings.TrimSpace(v))
	return strings.NewReplacer(" ", "", "　", "", "*", "", ":", "", "：", "", "_", "", "-", "", "(", "", ")", "", "（", "", "）", "").Replace(v)
}

func emailHeaderScore(h string) int {
	switch h {
	case "邮箱", "email", "e-mail", "mail", "邮箱地址", "电子邮箱", "电子邮件", "邮件地址", "emailaddress", "电子邮箱地址", "收件邮箱", "收件人邮箱":
		return 3
	}
	if strings.Contains(h, "邮箱") || strings.Contains(h, "email") || strings.Contains(h, "邮件") || strings.Contains(h, "mail") {
		return 2
	}
	return 0
}

func nameHeaderScore(h string) int {
	switch h {
	case "姓名", "name", "名字", "全名", "fullname", "收件人", "收件人姓名", "联系人", "称呼":
		return 3
	}
	if strings.Contains(h, "姓名") || strings.Contains(h, "名字") || strings.Contains(h, "联系人") || strings.Contains(h, "名称") {
		return 2
	}
	if strings.Contains(h, "name") && !strings.Contains(h, "user") {
		return 1
	}
	return 0
}

func detectHeader(rows [][]string) (headerIdx, nameCol, emailCol int) {
	limit := min(len(rows), headerScanRows)
	for i := 0; i < limit; i++ {
		bestEmail, bestEmailScore := -1, 0
		for c, cell := range rows[i] {
			if isValidMailbox(strings.TrimSpace(cell)) {
				continue
			}
			if s := emailHeaderScore(normalizeHeader(cell)); s > bestEmailScore {
				bestEmail, bestEmailScore = c, s
			}
		}
		if bestEmail < 0 {
			continue
		}
		bestName, bestNameScore := -1, 0
		for c, cell := range rows[i] {
			if c == bestEmail {
				continue
			}
			if s := nameHeaderScore(normalizeHeader(cell)); s > bestNameScore {
				bestName, bestNameScore = c, s
			}
		}
		return i, bestName, bestEmail
	}
	return -1, -1, -1
}

// detectColumnsByContent is the fallback when no header is recognised: the
// column holding the most valid emails wins, and the first mostly-text column
// beside it is used as the name.
func detectColumnsByContent(rows [][]string) (nameCol, emailCol int) {
	emailHits := map[int]int{}
	textHits := map[int]int{}
	for _, row := range rows {
		for c, cell := range row {
			v := strings.TrimSpace(cell)
			if v == "" {
				continue
			}
			if _, _, ok := normalizeImportedEmail(v); ok {
				emailHits[c]++
			} else if !isNumeric(v) {
				textHits[c]++
			}
		}
	}
	emailCol, best := -1, 0
	for c, n := range emailHits {
		if n > best || (n == best && c < emailCol) {
			emailCol, best = c, n
		}
	}
	if emailCol < 0 {
		return -1, -1
	}
	nameCol, best = -1, 0
	for c, n := range textHits {
		if c == emailCol {
			continue
		}
		if n > best || (n == best && c < nameCol) {
			nameCol, best = c, n
		}
	}
	return nameCol, emailCol
}

func isNumeric(v string) bool {
	_, err := strconv.ParseFloat(v, 64)
	return err == nil
}

func splitEmailCell(v string) []string {
	parts := strings.FieldsFunc(v, func(r rune) bool {
		return r == ';' || r == '；' || r == ',' || r == '，' || r == '\n' || r == '\r' || r == '、'
	})
	out := parts[:0]
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func normalizeImportedEmail(v string) (email, name string, ok bool) {
	v = strings.TrimSpace(v)
	if len(v) > 7 && strings.EqualFold(v[:7], "mailto:") {
		v = strings.TrimSpace(v[7:])
	}
	if strings.Contains(v, "<") {
		addr, err := mail.ParseAddress(v)
		if err != nil {
			return "", "", false
		}
		v, name = addr.Address, strings.TrimSpace(addr.Name)
	}
	if !isValidMailbox(v) {
		return "", "", false
	}
	return v, clipString(name, 100), true
}

func columnLetters(idx int) string {
	s := ""
	for idx >= 0 {
		s = string(rune('A'+idx%26)) + s
		idx = idx/26 - 1
	}
	return s
}

func readCSVRows(data []byte) ([][]string, error) {
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	if !utf8.Valid(data) {
		// Excel on Chinese Windows saves CSV in GBK/GB18030 by default.
		decoded, err := simplifiedchinese.GB18030.NewDecoder().Bytes(data)
		if err != nil {
			return nil, errors.New("CSV 文件编码无法识别，请另存为 UTF-8 编码后重试")
		}
		data = decoded
	}
	reader := csv.NewReader(bytes.NewReader(data))
	reader.FieldsPerRecord = -1
	reader.LazyQuotes = true
	if first, _, _ := bytes.Cut(data, []byte("\n")); bytes.Count(first, []byte(";")) > bytes.Count(first, []byte(",")) {
		reader.Comma = ';'
	} else if bytes.Count(first, []byte("\t")) > bytes.Count(first, []byte(",")) {
		reader.Comma = '\t'
	}
	var rows [][]string
	for {
		rec, err := reader.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("CSV 解析失败：%w", err)
		}
		rows = append(rows, rec)
		if len(rows) > maxImportRows+headerScanRows {
			break
		}
	}
	return rows, nil
}
