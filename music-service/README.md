# Music catalogue

Python 3.13 service exposing metadata only. Run `pip install -r requirements.txt`, then `uvicorn main:app --port 8890` from this directory. Run offline tests with `python -m pytest`. The optional `python smoke.py` contacts YouTube Music. No credentials are required. `/tracks/{id}` uses watch playlist metadata and requires an exact ID match. `/charts?country=PK` lists popular artists, and `/artists/{id}` includes similar ones in Related.
