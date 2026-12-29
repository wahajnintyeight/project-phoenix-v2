import re
from urllib.parse import urlsplit, urlunsplit

VIDEO = re.compile(r"^[A-Za-z0-9_-]{11}$")
KIND = r"\b(live|remix|cover|karaoke|sped up|acoustic|demo|instrumental)\b"
# Only inside brackets or after a dash, so "Live and Let Die" is not a live take.
VERSION = re.compile(r"[(\[][^)\]]*?" + KIND + r"|\s[-–—]\s.*?" + KIND, re.I)


def artwork(item):
    images = item.get("thumbnails") or item.get("thumbnail") or []
    if not isinstance(images, list) or not images:
        return ""
    url = images[-1].get("url") or ""
    return re.sub(r"=w\d+-h\d+", "=w600-h600", url)


def people(items):
    return [{"ID": x.get("id") or "", "Name": x.get("name") or ""} for x in items or [] if isinstance(x, dict)]


def duration(value):
    parts = str(value or "").split(":")
    if len(parts) not in (2, 3) or not all(x.isdigit() for x in parts):
        return 0
    total = 0
    for part in parts:
        total = total * 60 + int(part)
    return total


def music(item, kind=None):
    kind = kind or {"song": "song", "album": "album", "artist": "artist"}.get(item.get("resultType"), "song")
    title = item.get("title") or item.get("name") or item.get("artist") or ""
    ident = item.get("videoId") if kind == "song" else item.get("browseId")
    album = item.get("album")
    match = VERSION.search(title)
    return {"ID": ident or "", "Type": kind, "Title": title, "Artists": people(item.get("artists")),
            "Album": {"ID": album.get("id") or "", "Name": album.get("name") or ""} if isinstance(album, dict) else None,
            "Artwork": artwork(item), "Duration": item.get("duration_seconds") or duration(item.get("length")),
            "Year": str(item.get("year") or ""), "Explicit": bool(item.get("isExplicit")),
            "Disc": item.get("discNumber") or 0, "Number": item.get("trackNumber") or 0,
            "Playable": kind == "song" and bool(ident and VIDEO.fullmatch(ident)) and item.get("isAvailable", True),
            "Version": (match[1] or match[2]).lower() if match else ""}
