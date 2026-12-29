# Music catalogue

Python 3.13 service exposing metadata only. Run `pip install -r requirements.txt`, then `uvicorn main:app --port 8890` from this directory. Run offline tests with `python -m pytest`. The optional `python smoke.py` contacts YouTube Music. No credentials are required. `/tracks/{id}` searches metadata and only returns an exact ID match; the provider does not guarantee ID searches will find every track.
