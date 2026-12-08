# dsc-extras

`dsc-extras` is a collection of independently useful resources and extensions
for [DSC v3](https://github.com/PowerShell/DSC). Each component lives in its own
directory and can be built, tested, and released independently.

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
