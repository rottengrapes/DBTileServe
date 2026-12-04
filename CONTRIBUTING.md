# Contributing to dbtile_serve

Thank you for your interest in contributing to **dbtile_serve**! As an open-source project, we welcome contributions from the community, including bug reports, documentation improvements, feature suggestions, and code contributions.

---

## Code of Conduct

We are committed to providing a welcoming, inclusive, and harassment-free environment for everyone. Please be respectful and constructive in all discussions, issues, and pull requests.

---

## How Can I Contribute?

### 1. Reporting Bugs
- Search existing [Issues](../../issues) to check whether the problem has already been reported.
- If not, open a new issue describing:
  - The behavior you observed vs. expected behavior.
  - Steps to reproduce.
  - Database engine and version (e.g., PostgreSQL 15 / PostGIS 3.3, MySQL 8.0, SQL Server 2022, MongoDB 6.0).
  - Relevant logs or error messages (redact any credentials or private URLs).

### 2. Suggesting Enhancements
- Open an issue explaining the feature and why it would benefit users.
- Outline possible API or configuration changes.

### 3. Pull Requests (PRs)
1. Fork the repository and create your branch from `main`:
   ```bash
   git checkout -b feature/your-feature-name
   ```
2. Make your modifications following our code style.
3. Test your changes locally:
   ```bash
   make test
   ```
4. Format and lint your code:
   ```bash
   make fmt
   make vet
   ```
5. Commit your changes with clear, descriptive commit messages.
6. Push to your fork and submit a Pull Request to `main`.

---

## Development Setup

### Prerequisites
* **Go 1.23+** installed locally.
* **Docker & Docker Compose** (optional, for running database engines and container builds).

### Building and Running
```bash
# Clone the repository
git clone https://github.com/your-org/dbtile_serve.git
cd dbtile_serve

# Copy environment template
cp .env.example .env

# Compile binary
make build

# Run application
make run
```

---

## Coding Standards

* **Idiomatic Go**: Adhere to standard Go conventions and run `gofmt` on all source files.
* **Error Handling**: Return errors with contextual wrapping (`fmt.Errorf("...: %w", err)`) instead of swallowing them.
* **Security**: Never hardcode database connection strings, passwords, or keys into code, templates, or documentation.
* **Documentation**: Update [docs/](docs/) when adding or modifying configuration options, API routes, or database query parameters.

---

## License

By contributing to `dbtile_serve`, you agree that your contributions will be licensed under the [Apache License, Version 2.0](LICENSE).
