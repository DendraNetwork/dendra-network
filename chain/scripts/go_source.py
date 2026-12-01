"""Locate Go declarations while ignoring braces in strings and comments."""
from functools import lru_cache
import hashlib
import re


def masked(text):
    pattern = r'//[^\n]*|/\*[\s\S]*?\*/|"(?:\\.|[^"\\])*"|`[^`]*`|\'(?:\\.|[^\'\\])*\''
    return re.sub(pattern, lambda m: re.sub(r"[^\n]", " ", m[0]), text)


def closing(text, start):
    pairs = {"(": ")", "[": "]", "{": "}"}
    stack = [pairs[text[start]]]
    for i in range(start+1, len(text)):
        char = text[i]
        if char in pairs:
            stack.append(pairs[char])
        elif char in ")]}":
            if not stack or char != stack.pop():
                raise ValueError("unbalanced Go declaration")
            if not stack:
                return i
    raise ValueError("unfinished Go declaration")


@lru_cache(maxsize=512)
def declarations(path):
    text = path.read_text(encoding="utf-8")
    clean = masked(text)
    functions = []
    for match in re.finditer(r"(?m)^func\s+(?:\(([^)]+)\)\s+)?([A-Za-z_]\w*)", clean):
        receiver, name = match.groups()
        pos = match.end()
        while clean[pos].isspace(): pos += 1
        if clean[pos] == "[":
            pos = closing(clean, pos)+1
            while clean[pos].isspace(): pos += 1
        if clean[pos] != "(":
            raise ValueError("cannot locate parameters of " + name)
        pos = closing(clean, pos)+1
        while pos < len(clean):
            if clean[pos] in "([":
                pos = closing(clean, pos)+1
            elif clean[pos] == "{":
                prefix = clean[match.end():pos].rstrip()
                if re.search(r"\b(struct|interface)$", prefix):
                    pos = closing(clean, pos)+1
                    continue
                break
            else:
                pos += 1
        if pos == len(clean):
            raise ValueError("cannot locate body of " + name)
        end = closing(clean, pos)+1
        symbol = (receiver.split()[-1].lstrip("*") + "." if receiver else "") + name
        code = text[match.start():end]
        functions.append((text.count("\n", 0, match.start())+1, text.count("\n", 0, end)+1, symbol,
                          hashlib.sha256(code.encode()).hexdigest(), code))
    named = set(re.findall(r"(?m)^(?:type|var|const)\s+([A-Za-z_]\w*)", clean))
    named.update(function[2] for function in functions)
    return text.splitlines(), functions, named


def source_site(root, filename, line, column, rule):
    from pathlib import Path
    path = Path(filename)
    path = (path if path.is_absolute() else root / path).resolve()
    relative = path.relative_to(root).as_posix()
    lines, functions, _ = declarations(path)
    if not 1 <= line <= len(lines):
        raise ValueError("finding line is outside " + relative)
    symbol, digest = "<package>", hashlib.sha256(lines[line-1].strip().encode()).hexdigest()
    for first, last, name, function_hash, _ in functions:
        if first <= line <= last:
            symbol, digest = name, function_hash
            break
    return dict(rule=rule, file=relative, symbol=symbol, line=line, column=column, code_sha256=digest)


def function_text(root, filename, symbol):
    path = (root / filename).resolve()
    path.relative_to(root)
    _, functions, _ = declarations(path)
    for _, _, name, _, code in functions:
        if name == symbol:
            return code
    return ""


def reference_exists(root, filename, symbol):
    path = (root / filename).resolve()
    path.relative_to(root)
    _, _, named = declarations(path)
    return symbol in named or any(name.endswith("."+symbol) for name in named)
