### Bug fixes

- An interrupted `import-messenger` run no longer skips unread conversations when conversations are added to or removed from the export before it resumes. If the conversations before the saved position changed, or an earlier version saved the position, the import reads the whole export again without duplicating messages. To pick up conversations an earlier version skipped, run the import again.
