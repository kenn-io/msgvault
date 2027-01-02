# Runs generate_demo_data.py. Trixie ships SQLite 3.46+, needed for OCTET_LENGTH
# in internal/store/schema.sql.
FROM ghcr.io/astral-sh/uv:0.9.5-python3.12-trixie-slim@sha256:f7bde3db50039a357574214936cd3a38dcb973d7f85cb3e142ec2df9e9434349
