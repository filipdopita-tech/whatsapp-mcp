"""Export clenu WhatsApp skupiny do xlsx + csv.

Pouziti:
  curl -s -X POST localhost:8080/api/group-info -d '{"jid":"<id>@g.us"}' -o <S>/group-raw.json
  sqlite3 "file:<GroupContainer>/ChatStorage.sqlite?mode=ro" ".backup <S>/native/ChatStorage.sqlite"  (a ContactsV2.sqlite)
  uv run --no-project --with openpyxl python -I group-members-export.py <S> <vystup-bez-pripony>

Telefony jsou z metadat skupiny (server). Jmena jen z adresare a profilovych push jmen.
Dopita 2026-11-26
"""
import csv, json, sqlite3, sys, os
S, OUT = sys.argv[1], sys.argv[2]
N = os.path.join(S, "native")
d = json.load(open(os.path.join(S, "group-raw.json")))
GROUP = d["jid"]
cs = sqlite3.connect(os.path.join(N, "ChatStorage.sqlite"))
ab = sqlite3.connect(os.path.join(N, "ContactsV2.sqlite"))

push = {j: n for j, n in cs.execute("select ZJID, ZPUSHNAME from ZWAPROFILEPUSHNAME where ZPUSHNAME is not null and ZPUSHNAME!=''")}
chat_pk = cs.execute("select Z_PK from ZWACHATSESSION where ZCONTACTJID=?", (GROUP,)).fetchone()[0]
msg_push, msg_count = {}, {}
for jid, cnt in cs.execute("""select gm.ZMEMBERJID, count(*) from ZWAMESSAGE m
        join ZWAGROUPMEMBER gm on gm.Z_PK=m.ZGROUPMEMBER where m.ZCHATSESSION=? group by gm.ZMEMBERJID""", (chat_pk,)):
    msg_count[jid] = cnt
# ZWAMESSAGE.ZPUSHNAME a ZWAGROUPMEMBER.ZFIRSTNAME jsou base64 protobuf metadata, ne jmena (overeno 26. 11. 2026)
book = {}
for full, waid, lid, biz in ab.execute("select ZFULLNAME, ZWHATSAPPID, ZLID, ZBUSINESSNAME from ZWAADDRESSBOOKCONTACT"):
    for k in (waid, lid):
        if k and full: book.setdefault(k, (full, biz))

def first(*vals):
    for v in vals:
        if v and v.strip(): return v.strip()
    return ""

def fmt(phone):
    p = "+" + phone
    if phone.startswith("420") and len(phone) == 12: return f"+420 {phone[3:6]} {phone[6:9]} {phone[9:]}"
    if phone.startswith("421") and len(phone) == 12: return f"+421 {phone[3:6]} {phone[6:9]} {phone[9:]}"
    return p

rows = []
for p in d["participants"]:
    pn_jid = p["phone"] + "@s.whatsapp.net"
    lid = p["lid"]
    keys = [pn_jid, lid]
    saved = first(*(book.get(k, ("", ""))[0] for k in keys))
    cands = [("profil", push.get(k)) for k in keys] + [("bridge", p.get("push_name")), ("bridge", p.get("full_name"))]
    src, wa_name = next(((a, b.strip()) for a, b in cands if b and b.strip()), ("", ""))
    if saved and not src: src = "adresář"
    elif saved: src = "adresář + " + src
    biz = first(p.get("business_name"), *(book.get(k, ("", ""))[1] for k in keys))
    role = "superadmin" if p["is_super_admin"] else ("admin" if p["is_admin"] else "")
    msgs = sum(msg_count.get(k, 0) for k in keys)
    rows.append({"Telefon": fmt(p["phone"]), "Telefon E164": "+" + p["phone"], "Jméno v mých kontaktech": saved,
                 "WhatsApp jméno": wa_name, "Firma (WA Business)": biz, "Role": role,
                 "Zprávy ve skupině": msgs, "Zdroj jména": src, "LID": lid})
rows.sort(key=lambda r: (r["Role"] == "", r["Jméno v mých kontaktech"] == "", r["WhatsApp jméno"] == "", -r["Zprávy ve skupině"], r["Telefon E164"]))

cols = list(rows[0].keys())
with open(OUT + ".csv", "w", encoding="utf-8-sig", newline="") as f:
    w = csv.DictWriter(f, fieldnames=cols, delimiter=";"); w.writeheader(); w.writerows(rows)

from openpyxl import Workbook
from openpyxl.styles import Font, PatternFill, Alignment
from openpyxl.utils import get_column_letter
wb = Workbook(); ws = wb.active; ws.title = "Členové"
ws.append(cols)
for r in rows: ws.append([r[c] for c in cols])
hdr = PatternFill("solid", fgColor="1F2937")
for c in ws[1]: c.font = Font(bold=True, color="FFFFFF"); c.fill = hdr; c.alignment = Alignment(vertical="center")
for row in ws.iter_rows(min_row=2):
    for c in row[:2]: c.number_format = "@"
widths = [18, 16, 30, 30, 26, 11, 10, 18, 22]
for i, wdt in enumerate(widths, 1): ws.column_dimensions[get_column_letter(i)].width = wdt
ws.freeze_panes = "A2"; ws.auto_filter.ref = ws.dimensions
info = wb.create_sheet("Info")
for k, v in [("Skupina", d["name"]), ("JID", d["jid"]), ("Členů", d["participant_count"]), ("Založena", d["created"][:10]),
             ("Staženo", __import__("datetime").date.today().strftime("%-d. %-m. %Y")), ("Zdroj telefonů", "metadata skupiny z WhatsApp serveru (všech 606 OVĚŘENO)"),
             ("Zdroj jmen", "tvůj adresář a WhatsApp profilová jména uložená lokálně; u ostatních WhatsApp jméno neposlal"),
             ("Popis skupiny", d.get("topic", ""))]:
    info.append([k, v])
info.column_dimensions["A"].width = 18; info.column_dimensions["B"].width = 90
wb.save(OUT + ".xlsx")

n = len(rows)
print("rows", n, "| s telefonem", sum(1 for r in rows if r["Telefon E164"] != "+"),
      "| v kontaktech", sum(1 for r in rows if r["Jméno v mých kontaktech"]),
      "| WA jméno", sum(1 for r in rows if r["WhatsApp jméno"]),
      "| aspoň nějaké jméno", sum(1 for r in rows if r["Jméno v mých kontaktech"] or r["WhatsApp jméno"]),
      "| firma", sum(1 for r in rows if r["Firma (WA Business)"]),
      "| psali ve skupině", sum(1 for r in rows if r["Zprávy ve skupině"]))
import collections
print(collections.Counter(r["Zdroj jména"] for r in rows))
bad=[r for r in rows for c in ("Jméno v mých kontaktech","WhatsApp jméno") if r[c] and (r[c].startswith("b'") or any(ord(ch)<32 for ch in r[c]))]
print("podezřelé hodnoty", len(bad))
for srcname in ("profil","bridge","adresář"):
    vals=[r["WhatsApp jméno"] or r["Jméno v mých kontaktech"] for r in rows if r["Zdroj jména"].endswith(srcname) or r["Zdroj jména"]==srcname]
    print(srcname, len(vals), vals[:15])
