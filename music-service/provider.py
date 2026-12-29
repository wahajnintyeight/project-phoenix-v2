from abc import ABC, abstractmethod
from functools import partial
import requests
from ytmusicapi import YTMusic
from normalize import artwork, music, people


class Provider(ABC):
    @abstractmethod
    def search(self, query, kind, limit): ...
    @abstractmethod
    def album(self, ident): ...
    @abstractmethod
    def artist(self, ident): ...
    @abstractmethod
    def track(self, ident): ...


class YTProvider(Provider):
    def __init__(self):
        session = requests.Session()
        session.request = partial(session.request, timeout=8)
        self.yt = YTMusic(requests_session=session)

    def search(self, query, kind, limit):
        rows = self.yt.search(query, filter=kind, limit=limit + 1)
        return {"Items": [music(x) for x in rows[:limit]], "More": len(rows) > limit}

    def album(self, ident):
        data = self.yt.get_album(ident)
        tracks = []
        for row in data.get("tracks") or []:
            row = dict(row)
            row["album"] = row.get("album") or {"id": ident, "name": data.get("title") or ""}
            row["thumbnails"] = row.get("thumbnails") or data.get("thumbnails")
            row["artists"] = row.get("artists") or data.get("artists")
            tracks.append(music(row))
        return {"ID": ident, "Title": data.get("title") or "", "Artists": people(data.get("artists")),
                "Artwork": artwork(data), "Year": str(data.get("year") or ""),
                "Tracks": tracks}

    def artist(self, ident):
        data = self.yt.get_artist(ident)
        def section(name, kind):
            return [music(x, kind) for x in (data.get(name) or {}).get("results", [])]
        return {"ID": ident, "Name": data.get("name") or "", "Artwork": artwork(data),
                "About": data.get("description") or "", "Songs": section("songs", "song"),
                "Albums": section("albums", "album"), "Singles": section("singles", "album"), "Partial": True}

    def track(self, ident):
        rows = self.yt.get_watch_playlist(ident, limit=1).get("tracks") or []
        if not rows or rows[0].get("videoId") != ident:
            raise LookupError("track not found")
        return music(rows[0])


class FixtureProvider(Provider):
    def __init__(self, fixtures):
        self.fixtures = fixtures
    def search(self, query, kind, limit):
        return self.fixtures[("search", query, kind, limit)]
    def album(self, ident):
        return self.fixtures[("album", ident)]
    def artist(self, ident):
        return self.fixtures[("artist", ident)]
    def track(self, ident):
        return self.fixtures[("track", ident)]
