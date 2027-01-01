import threading
import time
from concurrent.futures import ThreadPoolExecutor

import pytest
from fastapi.testclient import TestClient
from ytmusicapi.exceptions import YTMusicServerError

import main
from normalize import music
from provider import NotFound, YTProvider

SONG = "abcdefghijk"


class Fake:
    """A provider that counts its calls and answers with whatever it is told."""

    def __init__(self, answer=None):
        self.answer = answer or (lambda: {"ID": SONG})
        self.calls = 0

    def track(self, ident):
        self.calls += 1
        return self.answer()

    album = artist = chart = track

    def search(self, query, kind, limit):
        self.calls += 1
        return self.answer()


def fail(error):
    def answer():
        raise error
    return answer


@pytest.fixture
def client():
    main.cache.clear()
    main.inflight.clear()
    with TestClient(main.app) as c:
        yield c


def use(monkeypatch, answer=None):
    fake = Fake(answer)
    monkeypatch.setattr(main, "provider", fake)
    return fake


@pytest.mark.parametrize("title,version", [
    ("Live and Let Die", ""),
    ("Cover Me Up", ""),
    ("Demolition Man", ""),
    ("Song (Live)", "live"),
    ("Song (Live at Wembley)", "live"),
    ("Song - Live at Wembley", "live"),
    ("Song (2011 Remix)", "remix"),
    ("Song [Karaoke Version]", "karaoke"),
    ("Song - Acoustic", "acoustic"),
    ("Song (Sped Up)", "sped up"),
    ("Song (Alive Again)", ""),
    ("Song (feat. Someone) [Artist Remix]", "remix"),
])
def test_version_tags(title, version):
    assert music({"videoId": SONG, "title": title})["Version"] == version


def test_normalisation_survives_missing_fields():
    for row in ({}, {"title": None, "artists": None, "thumbnails": None}, {"artists": ["x", {"name": None}], "album": "x"},
                {"length": "soon", "thumbnails": [{}]}, {"duration_seconds": None, "thumbnails": {"url": "x"}}):
        out = music(row)
        assert out["Playable"] is False and out["ID"] == "" and out["Duration"] == 0
    assert music({"videoId": SONG, "title": "Song", "isAvailable": False})["Playable"] is False
    assert music({"videoId": SONG, "title": "Song", "length": "1:02:03"})["Duration"] == 3723


def test_requests_are_checked(client, monkeypatch):
    fake = use(monkeypatch)
    for path in ("/tracks/short", "/tracks/abc%2Fdefghij", "/albums/a.b", "/search", "/search?q=%20", "/search?q=x&type=videos",
                 "/search?q=x&limit=0", "/search?q=x&limit=41", "/search?q=" + "x" * 101,
                 "/charts?country=pk", "/charts?country=PAK", "/charts?country="):
        assert client.get(path).status_code in (400, 404), path
    assert fake.calls == 0


def test_cache(client, monkeypatch):
    fake = use(monkeypatch)
    now = [1000.0]
    monkeypatch.setattr(main.time, "monotonic", lambda: now[0])
    for _ in range(2):
        assert client.get("/tracks/" + SONG).status_code == 200
    assert fake.calls == 1
    now[0] += 86401
    client.get("/tracks/" + SONG)
    assert fake.calls == 2


@pytest.mark.parametrize("error,status", [
    (NotFound(), 404),
    (YTMusicServerError("Server returned HTTP 404: Not Found.\nx"), 404),
    (YTMusicServerError("Server returned HTTP 400: Bad Request.\nx"), 404),
    (YTMusicServerError("Server returned HTTP 429: Too Many Requests.\nx"), 429),
    (YTMusicServerError("No content returned by the server.\nx"), 404),
    (YTMusicServerError("Server returned HTTP 503: x"), 502),
    (ConnectionError(), 502),
    (KeyError("contents"), 502),
])
def test_failures_are_told_apart_and_not_kept(client, monkeypatch, error, status):
    fake = use(monkeypatch, fail(error))
    assert client.get("/tracks/" + SONG).status_code == status
    fake.answer = lambda: {"ID": SONG}
    assert client.get("/tracks/" + SONG).status_code == 200


def test_the_same_question_is_asked_once(client, monkeypatch):
    gate = threading.Event()
    fake = use(monkeypatch, lambda: gate.wait(5) and {"ID": SONG})
    with ThreadPoolExecutor(3) as pool:
        asks = [pool.submit(client.get, "/tracks/" + SONG) for _ in range(3)]
        time.sleep(0.3)
        gate.set()
        assert [a.result().status_code for a in asks] == [200] * 3
    assert fake.calls == 1


def test_a_slow_provider_does_not_hold_the_caller(client, monkeypatch):
    monkeypatch.setattr(main, "PATIENCE", 0.1)
    use(monkeypatch, lambda: time.sleep(0.5) or {"ID": SONG})
    assert client.get("/tracks/" + SONG).status_code == 502
    # It still finished, so the next caller has it.
    time.sleep(0.6)
    assert client.get("/tracks/" + SONG).status_code == 200


def test_charts_are_kept_apart_by_country(client, monkeypatch):
    fake = use(monkeypatch)
    for path in ("/charts", "/charts?country=PK", "/charts?country=ZZ", "/charts?country=PK"):
        assert client.get(path).status_code == 200
    assert fake.calls == 2


class FakeYT:
    def get_artist(self, ident):
        return {"name": "Band", "related": {"results": [{"title": "Alike", "browseId": "UC1", "thumbnails": [{"url": "https://x/y=w60-h60-l90"}]}]}}

    def get_charts(self, country):
        return {"countries": {}, "artists": [{"title": "Star of " + country, "browseId": "UC2", "rank": "1"}]}

    def get_album(self, ident):
        return {"title": "Record", "artists": [{"id": "a", "name": "Band"}], "thumbnails": [{"url": "https://x/y=w60-h60-l90"}],
                "tracks": [{"videoId": SONG, "title": "One", "duration_seconds": 5}, {"videoId": None, "title": "Gone"}]}

    def get_watch_playlist(self, ident, limit):
        return {"tracks": [{"videoId": SONG, "title": "One", "length": "3:59"}]}


def test_provider():
    yt = YTProvider.__new__(YTProvider)
    yt.yt = FakeYT()
    one, gone = yt.album("record")["Tracks"]
    assert one["Album"] == {"ID": "record", "Name": "Record"} and one["Artists"][0]["Name"] == "Band"
    assert one["Artwork"].startswith("https://x/y=w600-h600")
    assert one["Playable"] and not gone["Playable"]
    assert yt.track(SONG)["Duration"] == 239
    alike = yt.artist("band")["Related"][0]
    assert (alike["ID"], alike["Type"], alike["Title"]) == ("UC1", "artist", "Alike") and "=w600" in alike["Artwork"]
    star = yt.chart("PK")["Items"][0]
    assert (star["ID"], star["Type"], star["Title"]) == ("UC2", "artist", "Star of PK")
    with pytest.raises(NotFound):
        yt.track("zzzzzzzzzzz")
