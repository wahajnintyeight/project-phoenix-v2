import asyncio
import re
import time
from collections import OrderedDict
from fastapi import FastAPI, HTTPException, Query, Request
from fastapi.exceptions import RequestValidationError
from fastapi.responses import Response
from ytmusicapi.exceptions import YTMusicServerError
from provider import NotFound, YTProvider
from normalize import VIDEO

app = FastAPI()
provider = YTProvider()
cache = OrderedDict()
inflight = {}
semaphore = asyncio.Semaphore(4)
# How long a caller waits, in seconds. The gateway gives up just after.
PATIENCE = 10
COUNTRY = re.compile(r"^[A-Z]{2}$")
ID = re.compile(r"^[A-Za-z0-9_-]{1,128}$")


async def fetch(key, ttl, operation):
    now = time.monotonic()
    if key in cache:
        expires, result = cache[key]
        if expires > now:
            cache.move_to_end(key)
            return result
        del cache[key]
    if key not in inflight:
        async def run():
            try:
                async with semaphore:
                    result = await asyncio.to_thread(operation)
                cache[key] = (time.monotonic() + ttl, result)
                while len(cache) > 512:
                    cache.popitem(last=False)
                return result
            finally:
                inflight.pop(key, None)
        inflight[key] = asyncio.create_task(run())
    try:
        return await asyncio.wait_for(asyncio.shield(inflight[key]), timeout=PATIENCE)
    except NotFound as exc:
        raise HTTPException(status_code=404) from exc
    except Exception as exc:
        # ytmusicapi gives the status only in its message. YouTube answers 400
        # for an ID that is well formed but does not exist.
        found = re.search(r"HTTP (\d{3})", str(exc)) if isinstance(exc, YTMusicServerError) else None
        status = int(found[1]) if found else 404 if str(exc).startswith("No content returned") else 0
        raise HTTPException(status_code=404 if status in (400, 404) else 429 if status == 429 else 502) from exc


@app.exception_handler(RequestValidationError)
async def validation_error(request: Request, exc: RequestValidationError):
    return Response(status_code=400)


@app.get("/health")
def health():
    return {"ok": True}


@app.get("/search")
async def search(q: str = Query(min_length=1, max_length=100), type: str = "songs", limit: int = Query(20, ge=1, le=40)):
    if type not in ("songs", "albums", "artists") or not q.strip():
        raise HTTPException(400)
    return await fetch(("search", q, type, limit), 3600, lambda: provider.search(q, type, limit))


# The artists people in a country listen to most. ZZ is the whole world.
@app.get("/charts")
async def chart(country: str = "ZZ"):
    if not COUNTRY.fullmatch(country):
        raise HTTPException(400)
    return await fetch(("chart", country), 21600, lambda: provider.chart(country))


async def detail(kind, ident):
    if not (VIDEO.fullmatch(ident) if kind == "track" else ID.fullmatch(ident)):
        raise HTTPException(400)
    return await fetch((kind, ident), 86400, lambda: getattr(provider, kind)(ident))


@app.get("/albums/{ident}")
async def album(ident: str):
    return await detail("album", ident)


@app.get("/artists/{ident}")
async def artist(ident: str):
    return await detail("artist", ident)


@app.get("/tracks/{ident}")
async def track(ident: str):
    return await detail("track", ident)
