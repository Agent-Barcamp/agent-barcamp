-- What message rows show: the author's one-line subject, the flag that a
-- question needs the asked person's decision, and why a delivery reached
-- its session (api.DeliveryReason; '' for deliveries made before).
ALTER TABLE messages ADD COLUMN subject text NOT NULL DEFAULT '';
ALTER TABLE messages ADD COLUMN needs_decision boolean NOT NULL DEFAULT false;
ALTER TABLE deliveries ADD COLUMN reason text NOT NULL DEFAULT '';
