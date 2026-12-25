BEGIN;
CREATE SCHEMA social;
CREATE TABLE social.profiles (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), uid text UNIQUE NOT NULL,
 handle text UNIQUE NOT NULL, dob date NOT NULL, data jsonb NOT NULL, visible boolean NOT NULL
);
CREATE TABLE social.actions (
 actor uuid REFERENCES social.profiles ON DELETE CASCADE,
 peer uuid REFERENCES social.profiles ON DELETE CASCADE,
 kind text NOT NULL CHECK(kind IN ('pass','connect','block')),
 PRIMARY KEY(actor,peer), CHECK(actor<>peer)
);
CREATE INDEX incoming ON social.actions(peer,kind);
CREATE TABLE social.events (
 seq bigserial PRIMARY KEY, sender uuid NOT NULL REFERENCES social.profiles ON DELETE CASCADE,
 peer uuid NOT NULL REFERENCES social.profiles ON DELETE CASCADE,
 nonce uuid NOT NULL, kind text NOT NULL, body text NOT NULL,
 room uuid, created timestamptz DEFAULT now(), UNIQUE(sender,nonce)
);
CREATE INDEX sent ON social.events(sender,peer,seq);
CREATE INDEX received ON social.events(peer,seq);
CREATE TABLE social.reports (
 reporter uuid REFERENCES social.profiles ON DELETE SET NULL,
 subject uuid REFERENCES social.profiles ON DELETE SET NULL,
 reason text NOT NULL, created timestamptz DEFAULT now(), reviewed boolean DEFAULT false,
 UNIQUE(reporter,subject)
);
CREATE TABLE social.devices(token text PRIMARY KEY, owner uuid NOT NULL REFERENCES social.profiles ON DELETE CASCADE);
CREATE TABLE social.push_jobs(
 id bigserial PRIMARY KEY, sender uuid REFERENCES social.profiles ON DELETE CASCADE,
 owner uuid REFERENCES social.profiles ON DELETE CASCADE,
 token text REFERENCES social.devices ON DELETE CASCADE,
 kind text NOT NULL, due timestamptz DEFAULT now(), attempts int DEFAULT 0
);
CREATE INDEX pending_push ON social.push_jobs(due);
CREATE INDEX room_events ON social.events(room,kind) WHERE room IS NOT NULL;
COMMIT;
