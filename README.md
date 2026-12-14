# dsc-extras

`dsc-extras` is a collection of independently useful resources and extensions
for [DSC v3](https://github.com/PowerShell/DSC). Each component lives in its own
directory and can be built, tested, and released independently.

## Getting Started

Install [DSC v3](https://github.com/PowerShell/DSC/releases) before using these
resources. DSC Extras components are released independently; install only the
components you need.

### Manual installation

Download the appropriate ZIP archives from the
[DSC Extras releases](https://github.com/Bpoe/dsc-extras/releases) page.
For the Linux resources, select the `dscpm` (package management) and `dsclinux`
(services, groups, files, and directories) releases for your architecture
(AMD64 or ARM64). Extract each archive into its own directory, keeping the
executable and all DSC manifests together.

For example, after downloading the Linux AMD64 archives:

```bash
pm_dir="$HOME/.local/share/dsc-extras/dscpm"
linux_dir="$HOME/.local/share/dsc-extras/dsclinux"
mkdir -p "$pm_dir" "$linux_dir"
unzip dscpm-0.1.3-linux-amd64.zip -d "$pm_dir"
unzip dsclinux-0.0.4-linux-amd64.zip -d "$linux_dir"
chmod +x "$pm_dir/dscpm" "$linux_dir/dsclinux"
export PATH="$pm_dir:$linux_dir:$PATH"
```

Substitute the filenames for the versions and architecture you downloaded.
DSC discovers manifests on `PATH` by default. If you explicitly configure
`DSC_RESOURCE_PATH`, include both component directories in it as well,
preserving existing entries:

```bash
export DSC_RESOURCE_PATH="$pm_dir:$linux_dir${DSC_RESOURCE_PATH:+:$DSC_RESOURCE_PATH}"
```

Verify that DSC can discover the resources:

```bash
dsc resource list 'DscExtras.*/*'
```

Persist the relevant environment variables in your shell configuration or
configure them for the account or service that runs DSC. For system-wide
or root execution, install the components into trusted, administrator-owned
directories and configure that execution environment instead of using
user-writable directories.

For the Azure Key Vault extension, see its
[installation instructions](extensions/azure-keyvault/README.md#install).

### Deploy resources with dscpkg

For an even easier approach, use [dscpkg](https://github.com/Bpoe/dscpkg) to
deploy these resources. DSC Extras publishes its resources to a public DSC
Resource Repository at `https://bpoe.github.io/dsc-extras/`.

With DSC 3.3.0 or later and dscpkg installed, save the following configuration
as `00-resources.yaml`. It declares all six Linux resources using
`DscPkg/resources`, so you can deploy the resource dependencies themselves
with DSC:

```yaml
$schema: https://aka.ms/dsc/schemas/v3/bundled/config/document.json

variables:
  repositories:
  - https://bpoe.github.io/dsc-extras/

resources:
  - name: packages
    type: DscPkg/resources
    properties:
      resource: DscExtras.PackageManagement/packages
      repositories: "[variables('repositories')]"

  - name: aptRepositories
    type: DscPkg/resources
    properties:
      resource: DscExtras.PackageManagement/aptRepositories
      repositories: "[variables('repositories')]"

  - name: services
    type: DscPkg/resources
    properties:
      resource: DscExtras.Linux/services
      repositories: "[variables('repositories')]"

  - name: groups
    type: DscPkg/resources
    properties:
      resource: DscExtras.Linux/groups
      repositories: "[variables('repositories')]"

  - name: files
    type: DscPkg/resources
    properties:
      resource: DscExtras.Linux/files
      repositories: "[variables('repositories')]"

  - name: directories
    type: DscPkg/resources
    properties:
      resource: DscExtras.Linux/directories
      repositories: "[variables('repositories')]"
```

Apply the configuration:

```bash
sudo dsc config set --file 00-resources.yaml
sudo dsc resource list 'DscExtras.*/*'
```

dscpkg downloads the appropriate shared packages when needed. Its
`DscPkg/Discover` extension makes the installed resources available to DSC
without adding individual package directories to `DSC_RESOURCE_PATH`.
Use the same account (or explicitly configured shared package store) for
installation and subsequent DSC runs.

Without a `version` property, dscpkg installs the latest compatible stable
version when a resource is missing. It does not automatically upgrade an
already installed resource; specify a version for reproducible deployments.

See the [dscpkg documentation](https://github.com/Bpoe/dscpkg) for installation,
resource discovery, package stores, and persistent DSC server considerations.

## Components

- [Package management component (`dscpm`)](resources/package-management/README.md)
  provides `DscExtras.PackageManagement/aptRepositories` to manage APT
  repositories and `DscExtras.PackageManagement/packages` to manage repository
  packages and local archives in batched APT or DNF installation transactions. The
  compatibility manifest preserves
  `DscExtras.Apt/Repository` for existing DSC configurations; direct `dscapt`
  CLI users must migrate to `dscpm aptRepositories`. RHEL/Rocky/AlmaLinux 8, 9,
  and 10 use DNF/RPM; DNF repositories and DNF removal remain future scope.
- [Azure Key Vault secret extension (`dsckvsec`)](extensions/azure-keyvault/README.md)
  retrieves Azure Key Vault secrets for DSC's `secret()` configuration function.
- [Linux component (`dsclinux`)](resources/linux/README.md) provides
  `DscExtras.Linux/services` to manage systemd unit activation, persistent
  enablement, and persistent masking independently, for system and user scopes,
  and `DscExtras.Linux/groups` to manage local group existence, GID, and exact
  or selective supplementary membership. Omitted group properties remain
  unmanaged; `members: []` clears supplementary membership. Primary groups are
  not explicitly reassigned, although native GID changes may update local
  primary GIDs; filesystem ownership is not migrated. External LDAP/NIS groups
  are not managed. See the component guide for Docker-group inclusion and
  other DSC YAML examples.

## Linux files and directories

`DscExtras.Linux/files` manages regular files, and
`DscExtras.Linux/directories` manages directories. Both require an absolute
`path` string and accept `_exist` (boolean, default `true`), `owner` and
`group` (strings), and `mode` (an octal string). Files accept one write-only
content source selected from UTF-8 `content`, binary `contentBase64`, and
local `sourcePath`. Both content fields accept DSC `secureString` parameters.

Existing properties stay unmanaged when omitted. New files default to `0600`
and directories to `0700`. Set can remove a file or an empty directory with
`_exist: false`.

```yaml
$schema: https://aka.ms/dsc/schemas/v3/bundled/config/document.json
resources:
  - name: Application directory
    type: DscExtras.Linux/directories
    properties:
      path: /var/lib/example
  - name: Application configuration
    type: DscExtras.Linux/files
    dependsOn: ["[resourceId('DscExtras.Linux/directories', 'Application directory')]"]
    properties:
      path: /var/lib/example/config.txt
      content: "enabled=true\n"
```

See the Linux component guide for the complete schema, filesystem behavior,
and secret-extension configuration. [Linux files and directories](resources/linux/README.md#files-and-directories)

Resource names use a PascalCase namespace and plural camelCase type, as in
`DscExtras.PackageManagement/aptRepositories` and
`DscExtras.PackageManagement/packages`. `dnfRepositories` remains a future type.
