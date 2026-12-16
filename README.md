# justdownload 🔁

Hugging Face downloads that don't start over.

I got tired of model downloads from Hugging Face dying halfway and starting
over from zero. The official downloader seems tuned for datacenter links,
where the pipe never blips. On a normal connection, one small hiccup throws
away gigabytes. 😩

justdownload keeps every byte it already got, and picks up right where it
stopped.

🚧 **Early days.** There's nothing to download with yet.

## 🛠️ Hacking on it

PRs are welcome! 🙌 Found a bug or have an idea? Open an issue or send a PR.
Before you send one, run the tests:

```sh
go test -race ./...
```

## 📄 License

Apache-2.0. See [LICENSE](LICENSE).
