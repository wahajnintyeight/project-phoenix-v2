import json
from provider import YTProvider

p = YTProvider()
songs = p.search("Radiohead Creep", "songs", 5)
albums = p.search("Radiohead OK Computer", "albums", 5)
print(json.dumps({"songs": songs, "albums": albums}, indent=2))
if albums["Items"]:
    print(json.dumps(p.album(albums["Items"][0]["ID"]), indent=2))
