import { useId } from "react";
import { Select } from "./controls";
import { roleDisplayName } from "./RankMark";

export interface RoleChoice { value: string; label?: string; disabled?: boolean; reason?: string }
export const accountRoleChoices: readonly RoleChoice[] = ["developer", "admin", "member", "viewer"].map(value => ({ value }));

/** One quiet control for roles across account, user and invitation settings.
 * `placeholder` is what an unanswered choice reads ("Choose a role"), for a
 * flow where no role is held yet; without it a held role the options lack is
 * shown by its name, as on a person's page. */
export function RoleSelect({ value, onChange, label = "Role", options = accountRoleChoices, disabled = false, placeholder }: {
  value: string; onChange: (role: string) => void; label?: string; options?: readonly RoleChoice[]; disabled?: boolean; placeholder?: string;
}) {
  const id = useId();
  return <fieldset className="os-role-select" disabled={disabled}><Select id={id} label={label} value={value} onChange={next => { if (!disabled) onChange(next); }}>
    {value === "" && placeholder !== undefined ? <option value="" disabled>{placeholder}</option>
      : !options.some(option => option.value === value) ? <option value={value} disabled>{roleDisplayName(value)}</option> : null}
    {options.map(option => <option key={option.value} value={option.value} disabled={option.disabled} data-hint={option.reason}>{option.label ?? roleDisplayName(option.value)}</option>)}
  </Select></fieldset>;
}
