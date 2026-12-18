// What the activity list shows for each engine event: the text after the
// icon, and which icon. Package events (see internal/syncengine/packages.go)
// name the package with its kind's noun ("document"), which the event
// carries from the package-kind registry; nothing here names a kind.

// The icons an activity row can carry.
export type ActivityIcon = 'up' | 'down' | 'move' | 'trash' | 'copy' | 'warning' | null;

export interface ActivityLike {
    kind: string;
    relPath: string;
    noun?: string;
}

interface Presentation {
    icon: ActivityIcon;
    // label is the text before the path; "" shows just the path.
    label: (noun: string) => string;
}

const PRESENTATIONS: Record<string, Presentation> = {
    upload: {icon: 'up', label: () => 'Uploaded'},
    update: {icon: 'up', label: () => 'Updated'},
    download: {icon: 'down', label: () => 'Downloaded'},
    trash: {icon: 'trash', label: () => 'Removed'},
    'trash-folder': {icon: 'trash', label: () => 'Removed folder'},
    remove: {icon: 'trash', label: () => 'Removed'},
    'remove-folder': {icon: 'trash', label: () => 'Removed folder'},
    move: {icon: 'move', label: () => ''},
    'move-folder': {icon: 'move', label: () => ''},
    'keep-both': {icon: 'copy', label: () => 'Kept both copies of'},

    'add-package': {icon: 'down', label: (n) => `Added ${n}`},
    'move-package': {icon: 'move', label: (n) => `Moved ${n}`},
    'copy-package': {icon: 'copy', label: (n) => `Copied ${n} to`},
    'copy-package-failed': {icon: 'warning', label: (n) => `Could not copy ${n}`},
    'trash-package': {icon: 'trash', label: (n) => `Removed ${n}`},
    'remove-package': {icon: 'trash', label: (n) => `Removed ${n}`},
    'reject-pointer': {icon: 'warning', label: (n) => `Not a ${n} in this account:`},
};

// activityPresentation is the icon and text of one activity row.
export function activityPresentation(event: ActivityLike): {icon: ActivityIcon; text: string} {
    const p = PRESENTATIONS[event.kind];
    if (!p) return {icon: null, text: event.relPath};
    const label = p.label(event.noun || 'item');
    return {icon: p.icon, text: label ? `${label} ${event.relPath}` : event.relPath};
}
