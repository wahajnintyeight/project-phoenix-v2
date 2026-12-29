from abc import ABC, abstractmethod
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
        self.yt = YTMusic()

    def search(self, query, kind, limit):
        rows = self.yt.search(query, filter=kind, limit=limit + 1)
        return {"Items": [music(x) for x in rows[:limit]], "More": len(rows) > limit}

    def album(self, ident):
        data = self.yt.get_album(ident)
        return {"ID": ident, "Title": data.get("title") or "", "Artists": people(data.get("artists")),
                "Artwork": artwork(data), "Year": str(data.get("year") or ""),
                "Tracks": [music(x) for x in data.get("tracks") or []]}

    def artist(self, ident):
        data = self.yt.get_artist(ident)
        def section(name, kind):
            return [music(x, kind) for x in (data.get(name) or {}).get("results", [])]
        return {"ID": ident, "Name": data.get("name") or "", "Artwork": artwork(data),
                "About": data.get("description") or "", "Songs": section("songs", "song"),
                "Albums": section("albums", "album"), "Singles": section("singles", "album"), "Partial": True}

    def track(self, ident):
        # Search is metadata only; get_song can return streaming URLs.
        rows = self.yt.search(ident, filter="songs", limit=20)
        for item in rows:
            if item.get("videoId") == ident:
                return music(item)
        raise LookupError("track metadata unavailable")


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
