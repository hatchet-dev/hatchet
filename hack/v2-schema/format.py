#!/usr/bin/env python3
"""House formatter for sql/schema/v2.sql.

Aligns the column definitions inside CREATE TABLE blocks (name, type, the rest) and the trailing
comments inside CREATE TABLE and CREATE TYPE ... AS ENUM blocks. The body of a multi-line constraint
(a CHECK over several lines) is indented one level deeper with single spaces between tokens. A trailing comment that would push a
line past the width limit moves to its own line above the column. Everything outside those blocks is
left as it is, apart from trailing whitespace and the final newline.

Usage: format.py [--check] [--width N] FILE
"""
import re
import sys

WIDTH = 110
INDENT = "    "
# a column's type ends where one of these begins
REST_KEYWORDS = {"NOT", "NULL", "DEFAULT", "PRIMARY", "REFERENCES", "GENERATED", "CHECK", "UNIQUE",
                 "COLLATE", "CONSTRAINT"}
# lines inside a table block that are not column definitions
NON_COLUMN = re.compile(r"^\s*(CONSTRAINT|PRIMARY KEY|UNIQUE|CHECK|FOREIGN KEY|EXCLUDE|LIKE)\b", re.I)
TABLE_START = re.compile(r"^CREATE (?:UNLOGGED |TEMP |TEMPORARY )?TABLE\b.*\($")
ENUM_START = re.compile(r"^CREATE TYPE\b.*AS ENUM \($")
BLOCK_END = re.compile(r"^\)")


def split_comment(line):
    """Split 'code -- comment' at the first ' -- ' outside quotes; returns (code, comment or None)."""
    in_q = None
    i = 0
    while i < len(line) - 1:
        c = line[i]
        if in_q:
            if c == in_q:
                in_q = None
        elif c in ("'", '"'):
            in_q = c
        elif line[i:i + 2] == "--":
            return line[:i].rstrip(), line[i + 2:].strip()
        i += 1
    return line.rstrip(), None


def split_column(code):
    """'name type... rest' -> (name, type, rest); rest keeps a trailing comma on the line."""
    body = code.strip()
    trailing_comma = body.endswith(",")
    if trailing_comma:
        body = body[:-1].rstrip()
    tokens = body.split()
    name = tokens[0]
    typ = []
    i = 1
    while i < len(tokens) and tokens[i].upper() not in REST_KEYWORDS:
        typ.append(tokens[i])
        i += 1
    rest = " ".join(tokens[i:])
    return name, " ".join(typ), rest, trailing_comma


def format_table(lines, width):
    """lines: the body lines between 'CREATE TABLE (' and ')'. Returns new body lines."""
    cols = []  # (index, name, type, rest, comma, comment)
    continuation = set()  # lines inside a multi-line constraint, e.g. the body of a CHECK (...)
    depth = 0
    for idx, line in enumerate(lines):
        code, _ = split_comment(line)
        if depth > 0:
            continuation.add(idx)
        if NON_COLUMN.match(line) or depth > 0:
            depth += code.count("(") - code.count(")")
            continue
    for idx, line in enumerate(lines):
        if idx in continuation or not line.strip() or line.strip().startswith("--") or NON_COLUMN.match(line):
            continue
        code, comment = split_comment(line)
        if not code.strip():
            continue
        name, typ, rest, comma = split_column(code)
        cols.append((idx, name, typ, rest, comma, comment))
    if not cols:
        return [l.rstrip() for l in lines]
    name_w = max(len(c[1]) for c in cols) + 2
    type_w = max(len(c[2]) for c in cols) + 1
    out = list(lines)
    codes = {}
    for idx, name, typ, rest, comma, comment in cols:
        code = INDENT + name.ljust(name_w) + (typ.ljust(type_w) if rest else typ)
        code = code.rstrip() if not rest else code + rest
        code = code.rstrip() + ("," if comma else "")
        codes[idx] = code
    # trailing comments: one column for the block, unless it would overflow, then the comment goes above
    commented = [c for c in cols if c[5]]
    moved = set()
    for _ in range(2):
        candidates = [c for c in commented if c[0] not in moved]
        if not candidates:
            break
        col = max(len(codes[c[0]]) for c in candidates) + 2
        for c in candidates:
            if col + 3 + len(c[5]) > width:
                moved.add(c[0])
    candidates = [c for c in commented if c[0] not in moved]
    col = (max(len(codes[c[0]]) for c in candidates) + 2) if candidates else 0
    for idx, name, typ, rest, comma, comment in cols:
        code = codes[idx]
        if comment is None:
            out[idx] = code
        elif idx in moved:
            out[idx] = [INDENT + "-- " + comment, code]
        else:
            out[idx] = code.ljust(col) + "-- " + comment
    flat = []
    for idx, item in enumerate(out):
        if isinstance(item, list):
            flat.extend(item)
        elif idx in continuation:
            # the body of a multi-line constraint: one space between tokens, indented one level deeper
            code, comment = split_comment(item)
            body = re.sub(r"\s{2,}", " ", code.strip())
            indent = INDENT if body in (")", "),") else INDENT * 2
            flat.append(indent + body + ("  -- " + comment if comment else ""))
        else:
            flat.append(item.rstrip())
    return flat


def format_enum(lines, width):
    """Align trailing comments on enum values; nothing else."""
    vals = []
    for idx, line in enumerate(lines):
        if not line.strip() or line.strip().startswith("--"):
            continue
        code, comment = split_comment(line)
        vals.append((idx, INDENT + code.strip(), comment))
    out = [l.rstrip() for l in lines]
    commented = [v for v in vals if v[2]]
    col = max((len(v[1]) for v in commented), default=0) + 2
    for idx, code, comment in vals:
        if comment and col + 3 + len(comment) <= width:
            out[idx] = code.ljust(col) + "-- " + comment
        elif comment:
            out[idx] = INDENT + "-- " + comment + "\n" + code
        else:
            out[idx] = code
    flat = []
    for item in out:
        flat.extend(item.split("\n"))
    return flat


def format_file(text, width=WIDTH):
    lines = text.split("\n")
    out = []
    i = 0
    while i < len(lines):
        line = lines[i]
        kind = "table" if TABLE_START.match(line) else "enum" if ENUM_START.match(line) else None
        if kind:
            out.append(line.rstrip())
            j = i + 1
            while j < len(lines) and not BLOCK_END.match(lines[j]):
                j += 1
            body = lines[i + 1:j]
            out.extend(format_table(body, width) if kind == "table" else format_enum(body, width))
            i = j
            continue
        out.append(line.rstrip())
        i += 1
    result = "\n".join(out)
    return result.rstrip("\n") + "\n"


def main():
    args = [a for a in sys.argv[1:] if not a.startswith("--")]
    check = "--check" in sys.argv
    width = WIDTH
    for a in sys.argv[1:]:
        if a.startswith("--width="):
            width = int(a.split("=", 1)[1])
    path = args[0]
    before = open(path).read()
    after = format_file(before, width)
    if check:
        if before != after:
            print(f"{path}: not formatted (run v2fmt.py {path})")
            sys.exit(1)
        return
    if after != before:
        open(path, "w").write(after)
    print(f"{path}: {'reformatted' if after != before else 'already formatted'}")


if __name__ == "__main__":
    main()
