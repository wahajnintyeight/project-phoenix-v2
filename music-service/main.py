import asyncio
import re
import time
from collections import OrderedDict
from fastapi import FastAPI, HTTPException, Query, Request
from fastapi.exceptions import RequestValidationError
from fastapi.responses import Response
from provider import YTProvider
from normalize import VIDEO

app = FastAPI()
provider = YTProvider()
cache = OrderedDict()
inflight = {}
semaphore = asyncio.Semaphore(4)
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
        return await asyncio.wait_for(asyncio.shield(inflight[key]), timeout=10)
    except LookupError as exc:
        raise HTTPException(status_code=404) from exc
    except Exception as exc:
        status = getattr(getattr(exc, "response", None), "status_code", None)
        raise HTTPException(status_code=429 if status == 429 else 502) from exc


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
