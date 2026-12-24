# Agent instructions

## Always load

Always load [ARCHITECTURE.md](ARCHITECTURE.md) for repository work.

## Load for these tasks

- [CONTRIBUTING.md](CONTRIBUTING.md): `When building, testing, debugging, or reviewing a change`.
- [Code Standards](docs/appendix/code-standards.md): `When writing or reviewing code, scripts, or CI/build configuration in this repo`.
- [Build validation](docs/build-validation.md): `When changing the Containerfile, .tekton PipelineRuns, the module chart, or the build-validation lane`.
- [Project documentation standard](docs/appendix/project-documentation.md): `When creating, reorganizing, or reviewing project documentation`.
- [Installation and usage](docs/installation-and-usage.md): `When installing, configuring, or operating the database service`.
- [Component adoption](docs/component-adoption.md): `When adopting the database service in a component`.
- [External client-certificate login](docs/external-client-certificates.md): `When configuring External clientAuth or ClientCertificate claims against External providers`.

## AI-specific gotchas

- For the `DatabaseService` CRD's Helm upgrade behavior, see [README.md's installation section](README.md#installing-this-chart).
- Don't add implementation-status or phase-history claims to [README.md](README.md) or [ARCHITECTURE.md](ARCHITECTURE.md); past drafts repeatedly did this. See the ["Keep out" guidance](docs/appendix/project-documentation.md#readmemd) for [both files](docs/appendix/project-documentation.md#architecturemd).
- For test-level selection and environment requirements, see [CONTRIBUTING.md](CONTRIBUTING.md#test-environments) and [Code Standards](docs/appendix/code-standards.md#tests).
- Before changing API scope, resource names, or Secret keys, check [Architecture's stable contracts](ARCHITECTURE.md#stable-contracts).
