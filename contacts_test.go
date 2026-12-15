package main

import (
	"archive/zip"
	"bytes"
	"fmt"
	"html"
	"net/http"
	"strings"
	"testing"

	"golang.org/x/text/encoding/simplifiedchinese"
)

// buildTestXLSX writes a minimal workbook. Cells in sharedCols use the shared
// string table; others are written as inline strings, so both paths are covered.
func buildTestXLSX(t *testing.T, sheetName string, rows [][]string, sharedCols map[int]bool) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	write := func(name, body string) {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	write("[Content_Types].xml", `<?xml version="1.0" encoding="UTF-8"?><Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"/>`)
	write("xl/workbook.xml", fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships">
<sheets><sheet name="%s" sheetId="1" r:id="rId1"/></sheets></workbook>`, html.EscapeString(sheetName)))
	write("xl/_rels/workbook.xml.rels", `<?xml version="1.0" encoding="UTF-8"?>
<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">
<Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet1.xml"/>
</Relationships>`)

	var shared []string
	var sheet strings.Builder
	sheet.WriteString(`<?xml version="1.0" encoding="UTF-8"?><worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetData>`)
	for r, row := range rows {
		fmt.Fprintf(&sheet, `<row r="%d">`, r+1)
		for c, v := range row {
			if v == "" {
				continue // sparse cells, exercising the r="B3" column references
			}
			ref := fmt.Sprintf("%s%d", columnLetters(c), r+1)
			if sharedCols[c] {
				fmt.Fprintf(&sheet, `<c r="%s" t="s"><v>%d</v></c>`, ref, len(shared))
				shared = append(shared, v)
			} else {
				fmt.Fprintf(&sheet, `<c r="%s" t="inlineStr"><is><t>%s</t></is></c>`, ref, html.EscapeString(v))
			}
		}
		sheet.WriteString(`</row>`)
	}
	sheet.WriteString(`</sheetData></worksheet>`)
	write("xl/worksheets/sheet1.xml", sheet.String())

	var sst strings.Builder
	fmt.Fprintf(&sst, `<?xml version="1.0" encoding="UTF-8"?><sst xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" count="%d" uniqueCount="%d">`, len(shared), len(shared))
	for _, s := range shared {
		// Split into two rich-text runs to verify concatenation.
		half := len([]rune(s)) / 2
		rs := []rune(s)
		fmt.Fprintf(&sst, `<si><r><t>%s</t></r><r><t>%s</t></r></si>`, html.EscapeString(string(rs[:half])), html.EscapeString(string(rs[half:])))
	}
	sst.WriteString(`</sst>`)
	write("xl/sharedStrings.xml", sst.String())
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestParseRecipientSpreadsheetXLSXHeaderDetection(t *testing.T) {
	data := buildTestXLSX(t, "成员名单", [][]string{
		{"2025 春季摄影部名单"},
		{},
		{"序号", "部门", "姓名", "手机", "电子邮箱"},
		{"1", "摄影部", "陈同学", "13800000000", "chen@example.test"},
		{"2", "摄影部", "李同学", "", "li@example.test; li.backup@example.test"},
		{"3", "后期组", "王同学", "", "not-an-email"},
		{"4", "后期组", "", "", "CHEN@example.test"},
		{"5", "外联", "赵同学", "", ""},
		{"6", "外联", "", "", "Zhou Ming <zhou@example.test>"},
	}, map[int]bool{2: true, 4: true})

	res, err := parseRecipientSpreadsheet("名单.xlsx", data)
	if err != nil {
		t.Fatalf("parse failed: %v", err)
	}
	if res.Sheet != "成员名单" || res.HeaderRow != 3 || res.NameColumn != "姓名" || res.EmailColumn != "电子邮箱" {
		t.Fatalf("unexpected header detection: %+v", res)
	}
	want := []importedRecipient{
		{Name: "陈同学", Email: "chen@example.test", Row: 4},
		{Name: "李同学", Email: "li@example.test", Row: 5},
		{Name: "李同学", Email: "li.backup@example.test", Row: 5},
		{Name: "Zhou Ming", Email: "zhou@example.test", Row: 9},
	}
	if len(res.Recipients) != len(want) {
		t.Fatalf("expected %d recipients, got %+v", len(want), res.Recipients)
	}
	for i := range want {
		if res.Recipients[i] != want[i] {
			t.Fatalf("recipient %d: want %+v got %+v", i, want[i], res.Recipients[i])
		}
	}
	if res.Duplicates != 1 {
		t.Fatalf("expected 1 duplicate, got %d", res.Duplicates)
	}
	if len(res.Invalid) != 2 || res.Invalid[0].Row != 6 || res.Invalid[1].Reason != "缺少邮箱" {
		t.Fatalf("unexpected invalid rows: %+v", res.Invalid)
	}
}

func TestParseRecipientSpreadsheetFallbacks(t *testing.T) {
	// No header row: detect the email column by content, name from the text column.
	data := buildTestXLSX(t, "Sheet1", [][]string{
		{"张三", "zhang@example.test", "100"},
		{"李四", "lisi@example.test", "200"},
	}, nil)
	res, err := parseRecipientSpreadsheet("contacts.xlsx", data)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Recipients) != 2 || res.Recipients[0].Name != "张三" || res.Recipients[1].Email != "lisi@example.test" || res.EmailColumn != "B 列" {
		t.Fatalf("content fallback failed: %+v", res)
	}

	// English headers in a UTF-8 BOM CSV.
	csvData := []byte("\xef\xbb\xbfFull Name,Email Address\nAlice,alice@example.test\nBob,bob@example.test\n")
	res, err = parseRecipientSpreadsheet("list.csv", csvData)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Recipients) != 2 || res.Recipients[0].Name != "Alice" || res.NameColumn != "Full Name" {
		t.Fatalf("csv parse failed: %+v", res)
	}

	// GBK-encoded CSV as saved by Excel on Chinese Windows.
	gbk, err := simplifiedchinese.GBK.NewEncoder().Bytes([]byte("姓名,邮箱\n陈同学,chen@example.test\n"))
	if err != nil {
		t.Fatal(err)
	}
	res, err = parseRecipientSpreadsheet("gbk.csv", gbk)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Recipients) != 1 || res.Recipients[0].Name != "陈同学" {
		t.Fatalf("gbk csv parse failed: %+v", res)
	}

	// Legacy .xls and sheets without any email are rejected with a clear message.
	if _, err := parseRecipientSpreadsheet("old.xls", []byte{0xD0, 0xCF, 0x11, 0xE0, 0, 0}); err == nil || !strings.Contains(err.Error(), ".xlsx") {
		t.Fatalf("expected .xls rejection, got %v", err)
	}
	noEmail := buildTestXLSX(t, "Sheet1", [][]string{{"姓名", "电话"}, {"张三", "123"}}, nil)
	if _, err := parseRecipientSpreadsheet("x.xlsx", noEmail); err == nil || !strings.Contains(err.Error(), "邮箱列") {
		t.Fatalf("expected missing email column error, got %v", err)
	}
	if _, err := parseRecipientSpreadsheet("x.xlsx", []byte("PK\x03\x04garbage")); err == nil {
		t.Fatalf("expected corrupt xlsx error")
	}
}

func TestRecipientImportEndpointAndPersonalContacts(t *testing.T) {
	svc, handler, _ := newTestMailEnvWithStorage(t, nil, newFakeObjectStorage(false))
	minister := injectSession(svc, sessionUser{ID: "2", Username: "minister", DisplayName: "李部长", Permissions: []string{permCompose}})
	other := injectSession(svc, sessionUser{ID: "3", Username: "other", DisplayName: "张部长", Permissions: []string{permCompose}})
	noPerm := injectSession(svc, sessionUser{ID: "4", Username: "member", DisplayName: "普通成员"})

	// Spreadsheet import endpoint
	xlsx := buildTestXLSX(t, "名单", [][]string{{"姓名", "邮箱"}, {"陈同学", "chen@example.test"}, {"王同学", "wang@example.test"}}, map[int]bool{0: true})
	rec, body := doMultipartUpload(t, handler, "/api/v1/recipients/import", "file", "名单.xlsx", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet", xlsx, minister)
	if rec.Code != http.StatusOK {
		t.Fatalf("import failed: %d %s", rec.Code, rec.Body.String())
	}
	if got := body["data"].(map[string]any)["recipients"].([]any); len(got) != 2 || got[0].(map[string]any)["name"] != "陈同学" {
		t.Fatalf("unexpected import result: %v", body)
	}
	rec, _ = doMultipartUpload(t, handler, "/api/v1/recipients/import", "file", "a.docx", "", []byte("hello"), minister)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for unsupported file, got %d", rec.Code)
	}
	rec, _ = doMultipartUpload(t, handler, "/api/v1/recipients/import", "file", "big.csv", "text/csv", bytes.Repeat([]byte("a"), maxImportFileBytes+10), minister)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for oversized import, got %d", rec.Code)
	}
	rec, _ = doMultipartUpload(t, handler, "/api/v1/recipients/import", "file", "名单.xlsx", "", xlsx, noPerm)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 without mail.compose, got %d", rec.Code)
	}

	// Contact CRUD
	rec, body = doJSON(t, handler, http.MethodPost, "/api/v1/contacts", map[string]any{"name": "外部摄影师", "email": "photo@example.test"}, minister, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("create contact failed: %d %s", rec.Code, rec.Body.String())
	}
	contactID := int64(body["data"].(map[string]any)["id"].(float64))
	rec, _ = doJSON(t, handler, http.MethodPost, "/api/v1/contacts", map[string]any{"name": "重复", "email": "PHOTO@example.test"}, minister, nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 for duplicate contact email, got %d", rec.Code)
	}
	rec, _ = doJSON(t, handler, http.MethodPost, "/api/v1/contacts", map[string]any{"name": "坏", "email": "bad"}, minister, nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid email, got %d", rec.Code)
	}
	rec, body = doJSON(t, handler, http.MethodPut, fmt.Sprintf("/api/v1/contacts/%d", contactID), map[string]any{"name": "签约摄影师", "email": "photo@example.test"}, minister, nil)
	if rec.Code != http.StatusOK || body["data"].(map[string]any)["name"] != "签约摄影师" {
		t.Fatalf("update contact failed: %d %s", rec.Code, rec.Body.String())
	}

	// Batch upsert from an import: one new, one name refresh, one unchanged
	rec, body = doJSON(t, handler, http.MethodPost, "/api/v1/contacts/batch", map[string]any{"contacts": []map[string]string{
		{"name": "陈同学", "email": "chen@example.test"},
		{"name": "摄影师老王", "email": "photo@example.test"},
		{"name": "", "email": "chen@example.test"},
	}}, minister, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("batch upsert failed: %d %s", rec.Code, rec.Body.String())
	}
	stats := body["data"].(map[string]any)
	if stats["created"].(float64) != 1 || stats["updated"].(float64) != 1 {
		t.Fatalf("unexpected batch stats: %v", stats)
	}

	// Address books are private per user
	rec, body = doJSON(t, handler, http.MethodGet, "/api/v1/contacts", nil, minister, nil)
	if rec.Code != http.StatusOK || len(body["data"].([]any)) != 2 {
		t.Fatalf("expected 2 contacts for minister: %s", rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "ownerUserId") {
		t.Fatalf("owner id should not be exposed: %s", rec.Body.String())
	}
	rec, body = doJSON(t, handler, http.MethodGet, "/api/v1/contacts", nil, other, nil)
	if rec.Code != http.StatusOK || len(body["data"].([]any)) != 0 {
		t.Fatalf("other user must not see minister's contacts: %s", rec.Body.String())
	}
	rec, _ = doJSON(t, handler, http.MethodPut, fmt.Sprintf("/api/v1/contacts/%d", contactID), map[string]any{"name": "x", "email": "x@example.test"}, other, nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("other user update must be 404, got %d", rec.Code)
	}
	rec, _ = doJSON(t, handler, http.MethodDelete, fmt.Sprintf("/api/v1/contacts/%d", contactID), nil, other, nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("other user delete must be 404, got %d", rec.Code)
	}
	rec, _ = doJSON(t, handler, http.MethodDelete, fmt.Sprintf("/api/v1/contacts/%d", contactID), nil, minister, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("owner delete failed: %d", rec.Code)
	}
	rec, body = doJSON(t, handler, http.MethodGet, "/api/v1/contacts", nil, minister, nil)
	if len(body["data"].([]any)) != 1 {
		t.Fatalf("expected 1 contact after delete: %s", rec.Body.String())
	}
}
