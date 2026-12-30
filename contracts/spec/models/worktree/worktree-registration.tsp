import "@typespec/json-schema";
using TypeSpec.JsonSchema;

namespace Symmetry.Protocol;

model WorktreeRegistrationReadOnly {
  @minLength(0)
  @maxLength(256)
  branch?: string;
  head: LooseGitOid;
  dirty: boolean;
  @minValue(0)
  @maxValue(1000000)
  changed_paths: int64;
}

@jsonSchema
model WorktreeRegistration {
  schema_version: "symmetry.v2.worktree_registration";
  instance_id: Uuid;
  worktree_id: Sha256Hex;
  @minLength(1)
  @maxLength(256)
  git_dir_fs_id: string;
  @minLength(1)
  @maxLength(256)
  toplevel_fs_id: string;
  @minLength(0)
  @maxLength(256)
  git_common_dir_fs_id?: string;
  @minLength(1)
  @maxLength(1024)
  toplevel: string;
  @minLength(1)
  @maxLength(1024)
  git_dir: string;
  @minLength(0)
  @maxLength(1024)
  display_path?: string;
  read_only?: WorktreeRegistrationReadOnly;
}
