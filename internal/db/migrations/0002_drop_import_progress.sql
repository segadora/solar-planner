-- The built-in history import is gone (history is now loaded with plain SQL,
-- see import-from-solar-assistant.md), and import_progress was only its
-- bookkeeping. The previous release reads the table only from that import.
DROP TABLE IF EXISTS import_progress;
