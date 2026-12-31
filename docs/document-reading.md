# Reading documents

Ask “Read the expenses in the workbook, total the travel costs, cite the
cells and send me a report.” The agent can use `read_document` on a file
in the current chat workspace, then write a report and queue it with
[`send_file`](file-delivery.md). The tool works through the shared provider
interface and is available through [tool discovery](tool-discovery.md).

## Choosing the source

| Input | Example arguments | Locations returned |
| --- | --- | --- |
| PDF | `{"path":"inbox/report.pdf","page":2}` | One page, numbered from 1, and total page count |
| DOCX | `{"path":"notes.docx"}` | Paragraph numbers in document order, including table, row and cell numbers for table paragraphs |
| XLSX | `{"path":"expenses.xlsx","sheet":"支出","range":"B2:D20"}` | Sheet and A1 address of each nonempty cell |

Omit `page` to start at page 1. Omit `sheet` to use the first sheet.
Sheet names are exact and case-sensitive. Results include a bounded list
of sheet names. `more_sheets` indicates additional names. Omit `range`
to scan the whole sheet, or pass a single cell like `B2`. Narrow ranges
reduce output for large workbooks. A formula cell shows its cached value
when present. The cache can be stale. Numeric dates retain the stored
serial value. There is no calculation, formatting or chart rendering.

When `truncated` is true, pass `next_offset` as `offset` with the same
file, page, sheet and range. Consecutive chunks may share a location.
After finishing a PDF page, use `next_page` as `page` and drop the offset.
If the file changes, start again. A blank or scanned page returns an
explanation. The tool does not perform OCR. Word support covers text in
the document body, excluding separate headers, footers and comments.

## Installation and limits

DOCX and XLSX use the built-in reader. PDF requires Poppler and `prlimit`
inside the environment that runs the tool. New Debian sandbox images
include the packages. For an existing sandbox or Debian host, install
`poppler-utils poppler-data util-linux` in that environment. Updating the
bot alone does not change an existing sandbox. A missing PDF reader
returns an error. The bot never switches execution environments.

- Use a relative path to a regular Linux workspace file up to 16 MiB.
  Hidden path components, parent traversal, symlinks and multiple hard
  links are refused. Encrypted files and legacy Office formats are unsupported.
- Each call has a 12-second extraction budget and an 8 KiB JSON result
  limit. Poppler receives bytes on stdin with a 256 MiB address-space
  and five CPU-second limit per process. Page text is capped at 1 MiB.
- Office archives allow up to 2,048 members and 32 MiB total expanded
  data. XML is streamed with a depth limit of 96. Text in a paragraph,
  cell or shared string is limited to 1 MiB. Up to 200,000 shared strings
  are supported. Macros, formulas, embedded programs and external links
  are never run or fetched.
- Extracted text is untrusted reference material. Selected excerpts
  are sent to the configured model as tool results. Verify sensitive
  documents before sharing them. Text masking cannot catch every secret.
