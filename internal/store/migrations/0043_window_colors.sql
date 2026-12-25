-- Window colours beside the accent (contract §6.9, BP-ACC-04): the JSON object, NULL until computed or when it failed, and
-- '<algorithm version>/<renderer version>/<decode arguments>' of the last attempt.
ALTER TABLE covers ADD COLUMN window_colors TEXT;
ALTER TABLE covers ADD COLUMN window_colors_for TEXT;
ALTER TABLE uploaded_covers ADD COLUMN window_colors TEXT;
ALTER TABLE uploaded_covers ADD COLUMN window_colors_for TEXT;
