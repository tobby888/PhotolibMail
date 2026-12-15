package main

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"path"
	"strconv"
	"strings"
)

// Minimal, dependency-free .xlsx reader: enough to pull cell text out of
// worksheets for recipient import. Formulas yield their cached value.

type xlsxSheet struct {
	name string
	rows [][]string
}

func readXLSXSheets(data []byte) ([]xlsxSheet, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, errors.New("无法读取 Excel 文件，请确认文件为 .xlsx 格式且未损坏")
	}
	files := make(map[string]*zip.File, len(zr.File))
	for _, f := range zr.File {
		files[strings.TrimPrefix(f.Name, "/")] = f
	}

	shared, err := readXLSXSharedStrings(files["xl/sharedStrings.xml"])
	if err != nil {
		return nil, err
	}

	sheetPaths, sheetNames := resolveXLSXSheetPaths(files)
	if len(sheetPaths) == 0 {
		return nil, errors.New("Excel 文件中没有找到工作表")
	}
	out := make([]xlsxSheet, 0, len(sheetPaths))
	for i, p := range sheetPaths {
		f := files[p]
		if f == nil {
			continue
		}
		rows, err := readXLSXSheetRows(f, shared)
		if err != nil {
			return nil, err
		}
		out = append(out, xlsxSheet{name: sheetNames[i], rows: rows})
	}
	if len(out) == 0 {
		return nil, errors.New("Excel 文件中没有可读取的工作表")
	}
	return out, nil
}

func openXLSXEntry(f *zip.File) (io.ReadCloser, error) {
	if f.UncompressedSize64 > maxImportXMLEntryBytes {
		return nil, errors.New("Excel 文件内容过大，请拆分后再导入")
	}
	rc, err := f.Open()
	if err != nil {
		return nil, errors.New("Excel 文件已损坏，无法读取")
	}
	return struct {
		io.Reader
		io.Closer
	}{io.LimitReader(rc, maxImportXMLEntryBytes), rc}, nil
}

func resolveXLSXSheetPaths(files map[string]*zip.File) (paths, names []string) {
	type sheetRef struct {
		Name string `xml:"name,attr"`
		RID  string `xml:"http://schemas.openxmlformats.org/officeDocument/2006/relationships id,attr"`
	}
	var wb struct {
		Sheets []sheetRef `xml:"sheets>sheet"`
	}
	var rels struct {
		Rels []struct {
			ID     string `xml:"Id,attr"`
			Target string `xml:"Target,attr"`
		} `xml:"Relationship"`
	}
	decodeXLSXEntry(files["xl/workbook.xml"], &wb)
	decodeXLSXEntry(files["xl/_rels/workbook.xml.rels"], &rels)
	targets := make(map[string]string, len(rels.Rels))
	for _, r := range rels.Rels {
		t := r.Target
		if strings.HasPrefix(t, "/") {
			t = strings.TrimPrefix(t, "/")
		} else {
			t = path.Join("xl", t)
		}
		targets[r.ID] = t
	}
	for _, sh := range wb.Sheets {
		if t, ok := targets[sh.RID]; ok {
			paths = append(paths, t)
			names = append(names, sh.Name)
		}
	}
	if len(paths) == 0 {
		// Fallback for files without proper relationships.
		for i := 1; i <= 50; i++ {
			p := fmt.Sprintf("xl/worksheets/sheet%d.xml", i)
			if files[p] != nil {
				paths = append(paths, p)
				names = append(names, fmt.Sprintf("Sheet%d", i))
			}
		}
	}
	return paths, names
}

func decodeXLSXEntry(f *zip.File, dst any) {
	if f == nil {
		return
	}
	rc, err := openXLSXEntry(f)
	if err != nil {
		return
	}
	defer rc.Close()
	_ = xml.NewDecoder(rc).Decode(dst)
}

// readXLSXSharedStrings streams the shared string table; rich-text runs are concatenated.
func readXLSXSharedStrings(f *zip.File) ([]string, error) {
	if f == nil {
		return nil, nil
	}
	rc, err := openXLSXEntry(f)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	dec := xml.NewDecoder(rc)
	var (
		out   []string
		cur   strings.Builder
		inSI  bool
		inT   bool
		inRPh bool
	)
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, errors.New("Excel 共享字符串表解析失败")
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "si":
				inSI = true
				cur.Reset()
			case "t":
				inT = inSI
			case "rPh": // phonetic hints, not part of the visible text
				inRPh = true
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "si":
				out = append(out, cur.String())
				inSI = false
			case "t":
				inT = false
			case "rPh":
				inRPh = false
			}
		case xml.CharData:
			if inT && !inRPh {
				cur.Write(t)
			}
		}
	}
	return out, nil
}

func readXLSXSheetRows(f *zip.File, shared []string) ([][]string, error) {
	rc, err := openXLSXEntry(f)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	dec := xml.NewDecoder(rc)

	var (
		rows      [][]string
		row       []string
		rowIdx    = -1
		inRow     bool
		cellCol   int
		cellType  string
		nextCol   int
		inValue   bool
		inInlineT bool
		value     strings.Builder
		inCell    bool
	)
	flushRow := func() {
		for len(rows) < rowIdx {
			rows = append(rows, nil)
		}
		rows = append(rows, row)
	}
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, errors.New("Excel 工作表解析失败")
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "row":
				inRow = true
				row = nil
				nextCol = 0
				r := len(rows)
				if v := xmlAttr(t, "r"); v != "" {
					if n, err := strconv.Atoi(v); err == nil && n > 0 {
						r = n - 1
					}
				}
				rowIdx = max(r, len(rows))
			case "c":
				if !inRow {
					continue
				}
				inCell = true
				cellType = xmlAttr(t, "t")
				cellCol = nextCol
				if ref := xmlAttr(t, "r"); ref != "" {
					if c, ok := xlsxColumnIndex(ref); ok {
						cellCol = c
					}
				}
				value.Reset()
			case "v":
				inValue = inCell
			case "t":
				inInlineT = inCell && cellType == "inlineStr"
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "row":
				if inRow {
					flushRow()
					if len(rows) > maxImportRows+headerScanRows {
						return rows, nil
					}
				}
				inRow = false
			case "c":
				if inCell {
					text := resolveXLSXCell(cellType, value.String(), shared)
					if cellCol < 16384 {
						for len(row) <= cellCol {
							row = append(row, "")
						}
						row[cellCol] = text
					}
					nextCol = cellCol + 1
				}
				inCell = false
			case "v":
				inValue = false
			case "t":
				inInlineT = false
			}
		case xml.CharData:
			if inValue || inInlineT {
				value.Write(t)
			}
		}
	}
	return rows, nil
}

func resolveXLSXCell(cellType, raw string, shared []string) string {
	switch cellType {
	case "s":
		idx, err := strconv.Atoi(strings.TrimSpace(raw))
		if err != nil || idx < 0 || idx >= len(shared) {
			return ""
		}
		return shared[idx]
	case "b":
		if strings.TrimSpace(raw) == "1" {
			return "TRUE"
		}
		return "FALSE"
	default:
		return raw
	}
}

func xmlAttr(el xml.StartElement, name string) string {
	for _, a := range el.Attr {
		if a.Name.Local == name {
			return a.Value
		}
	}
	return ""
}

// xlsxColumnIndex converts a cell reference such as "AB12" to a zero-based column index.
func xlsxColumnIndex(ref string) (int, bool) {
	col := 0
	n := 0
	for _, r := range ref {
		if r >= 'A' && r <= 'Z' {
			col = col*26 + int(r-'A'+1)
			n++
		} else if r >= 'a' && r <= 'z' {
			col = col*26 + int(r-'a'+1)
			n++
		} else {
			break
		}
		if n > 3 {
			return 0, false
		}
	}
	if n == 0 {
		return 0, false
	}
	return col - 1, true
}
