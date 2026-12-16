# justdownload 🔁

`hf download`, but it doesn't start over.

I got tired of model downloads from Hugging Face dying halfway and starting
over from zero. The official downloader seems tuned for datacenter links,
where the pipe never blips. On a normal connection, one small hiccup throws
away gigabytes. 😩

justdownload keeps every byte it already got, and picks up right where it
stopped: after a dropped connection, after Ctrl-C, even after a reboot.

```sh
justdownload meta-llama/Llama-3.2-1B-Instruct
justdownload meta-llama/Llama-3.2-1B-Instruct config.json tokenizer.json
justdownload HuggingFaceM4/FineVision art/ --repo-type dataset --local-dir ./art
```

It's a drop-in: same arguments, same output, same exit codes as
`hf download`, and the files land in the same Hugging Face cache. So
`from_pretrained`, `hf download` and `hf cache` find them as if hf had
downloaded them. Your `hf auth login` token just works.

## 📦 Get it

- **Grab a binary** from the
  [releases](https://github.com/cryguy/justdownload/releases). That's all you
  need.
- **Or use Go:** `go install github.com/cryguy/justdownload/cmd/justdownload@latest`.
- **Or make it an `hf` command:** `hf extensions install cryguy/hf-justdownload`,
  then `hf justdownload ...` with the same arguments
  ([hf-justdownload](https://github.com/cryguy/hf-justdownload)). It needs an
  `hf` recent enough to have `hf extensions`.

## ⚙️ How it works

No magic: every file comes down over plain HTTPS, like aria2c would fetch
it, and lands in hf's own cache layout.

- 🚀 **Many connections.** Each file is split across up to 16 connections
  (`--connections`), and 2 files download at once (`--max-workers`).
- 💾 **Nothing is thrown away.** A half-done file waits in the cache as
  `blobs/<etag>.partial`, next to a small `.partial.state` listing what's
  finished. The next run only fetches what's missing.
- 🐢 **Slow is fine, stuck isn't.** It reconnects for as long as bytes keep
  coming. A file gives up only after 10 minutes with no new byte, and its
  partial stays for next time.
- ✅ **No half-baked files.** Every file is checked against its sha256 (or
  git hash for small files) before it goes in place.
- 🤝 **Plays nice with hf.** It takes hf's own lock files, so `hf` and
  justdownload never write the same file at the same time.
- 🌐 `HF_ENDPOINT`, `HF_HOME`, `HF_HUB_CACHE`, `HF_TOKEN`, `HF_HUB_OFFLINE`,
  `HTTPS_PROXY` and friends work as they do for hf.

One trade-off: hf's Xet downloader can fetch only the changed chunks of a
file you mostly have already. justdownload fetches whole files. Usually that
doesn't matter, since a new model version tends to change every weight.

## 🛠️ Hacking on it

PRs are welcome! 🙌 Found a bug or have an idea? Open an issue or send a PR.
Before you send one, run the tests:

```sh
go test -race ./...   # no network needed
scripts/e2e.sh        # the real thing, against huggingface.co
```

`scripts/e2e.sh` downloads a 1.5 GB model file, kills the download once
some of it is saved, and runs it again. Set `HF` to an `hf` executable and
it also checks that hf finds the file. `JD_HF_CLI=<hf> go test ./...` runs
the tests that compare against the real hf.

## 📄 License

Apache-2.0. See [LICENSE](LICENSE).
