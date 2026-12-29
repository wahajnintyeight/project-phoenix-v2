from fastapi.testclient import TestClient
import main
from normalize import music
from provider import FixtureProvider


def test_normalization():
    row = music({"videoId": "abcdefghijk", "title": "Live and Let Die", "artists": [{"id": "a", "name": "Artist"}]})
    assert row["Version"] == ""
    assert row["Playable"] is True
    assert music({"videoId": "abcdefghijk", "title": "Song (Live)"})["Version"] == "live"
    assert not music({"videoId": "bad", "title": "Song"})["Playable"]


def test_routes_offline(monkeypatch):
    main.cache.clear()
    monkeypatch.setattr(main, "provider", FixtureProvider({("track", "abcdefghijk"): {"ID": "abcdefghijk"}}))
    with TestClient(main.app) as client:
        assert client.get("/tracks/abcdefghijk").json() == {"ID": "abcdefghijk"}
        assert client.get("/tracks/invalid").status_code == 400
        assert client.get("/search", params={"q": "x", "type": "bad"}).status_code == 400
        assert client.get("/tracks/zzzzzzzzzzz").status_code == 404

