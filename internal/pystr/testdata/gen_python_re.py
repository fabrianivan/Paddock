# Records Python's repr() of some strings, and which characters Python's re treats as \w, \d and
# \s, for the Go port's differential test (TestRegexClassesMatchPython in internal/pystr).
#
#   python -I internal/pystr/testdata/gen_python_re.py > internal/pystr/testdata/python_re.json
import json, re, sys

samples = ["", "plain", "it's", 'say "hi"', 'both \' and "', "tab\there", "nl\nx", "back\\slash", "\x00\x1f\x7f", "é日🙂",
           "​ zero", "  sep", "\xa0nbsp", "\U0001F600", "퟿", "\x85"]
word = "".join(chr(c) for c in range(0, 0x3100) if re.fullmatch(r"\w", chr(c)))
digits = "".join(chr(c) for c in range(0, 0x20000) if re.fullmatch(r"\d", chr(c)))
spaces = "".join(chr(c) for c in range(0, 0x20000) if re.fullmatch(r"\s", chr(c)))
json.dump({"repr": [{"s": s, "repr": repr(s)} for s in samples], "word_upto_3100": word, "digits": digits, "spaces": spaces,
           "digit_values": [int(d) for d in digits]}, sys.stdout, ensure_ascii=False)
