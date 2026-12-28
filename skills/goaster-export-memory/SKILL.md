# goaster-export-memory

Export this GoAster agent's artefacts for import into another agent. Use only in the paired owner's private conversation.

1. Resolve the real user's home and verify that `<real user home>/.goaster/artefacts` is a real directory, not a symlink. Create an archive containing exactly one top-level `artefacts/` folder, including hidden files and empty directories. Preserve symlinks as links, never follow them, and report them so the receiver can check compatibility. Never archive the whole `.goaster` directory or include authentication files; if known authentication material is found in the tree, stop instead of exporting it or silently omitting it.
2. Explain that the export may contain private memories and files. It does not include environment variables, the running program, the GitHub fork, or files outside the artefacts folder. Export environment variables separately with `/getenv`; on older agents, check `/help` for the environment-download command.
3. Load `read-write-temp-files`. Create and validate the source ZIP in private task storage, outside the artefacts tree. If it is strictly smaller than 20,000,000 bytes, send it as `goaster-memory-YYYYMMDD-HHMMSS.zip`. Otherwise prepare all numbered parts before sending any.
4. Split the source ZIP into chunks of up to 18,000,000 bytes. Write each chunk as `chunk.bin` in its own ZIP, using ZIP_STORED (no additional compression); include only `chunk.bin` and the UTF-8 `manifest.json` described below. Name the parts `goaster-memory-YYYYMMDD-HHMMSS.partNNNN-of-NNNN.zip` with one timestamp and zero-padded numbering, starting at 1. Each complete part ZIP, including overhead, must be strictly smaller than 20,000,000 bytes. Limit the default export to 14 parts so the set can fit within a standard 256 MiB retained-upload scope with room for ZIP overhead; check the combined size of all outer ZIPs, not just the source ZIP. Existing uploads can reduce available space. If the set exceeds the supported part count or available transfer/storage limits, stop and report the limit rather than sending an incomplete set.
5. Validate every part, then reconstruct the source ZIP from the parts in private storage and verify its original size, SHA-256, and ZIP integrity before sending. Send each ZIP privately to the same conversation, in order. If required for `send_file`, stage only the intended outgoing files in the private artefact workspace after creating the source ZIP, and remove only those task-created files when done. Report confirmed deliveries and any failures; do not claim delivery for uncertain sends. Clean up task storage according to `read-write-temp-files`.
6. Tell the owner to send the single ZIP or each numbered ZIP in a separate message to the new agent, in the same private conversation and topic, then invoke `goaster-import-memory`. They do not need to concatenate parts manually. The import replaces the new agent's artefacts only after separate confirmation. Tell the owner to save `goaster.env` securely after a separate export from the old agent and to attach it with `/env` on the new agent.

## Multipart manifest

Use exactly these fields in each `manifest.json` (decimal JSON integers for indices, counts, and byte sizes; lowercase hexadecimal strings for hashes):

- `format`: `goaster-memory-parts-v1`.
- `export_id`: a unique ID for this export (generate a UUID once, shared by every part).
- `part_index`, `part_count`: one-based index and total count; match the filename.
- `archive_size`, `archive_sha256`: byte size and SHA-256 of the entire original ZIP.
- `chunk_size`, `chunk_sha256`: byte size and SHA-256 of this part's `chunk.bin`.
