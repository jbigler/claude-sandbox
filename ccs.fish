# Installed by ccs's install.sh; `ccs update` overwrites it.
set -l cmds shell setup manage manager allow port package secret status update help
set -l top "not __fish_seen_subcommand_from $cmds"
set -l session "not __fish_seen_subcommand_from manager allow port package secret status update help"

complete -c ccs -f
complete -c ccs -n $top -a shell -d 'Open bash in the sandbox'
complete -c ccs -n $top -a setup -d 'Log in, change settings and plugins'
complete -c ccs -n $top -a manager -d 'Managers that run all the time'
complete -c ccs -n $top -a allow -d 'Allow a domain for this project'
complete -c ccs -n $top -a port -d 'Open a host port for this project'
complete -c ccs -n $top -a package -d 'Add Debian packages for this project'
complete -c ccs -n $top -a secret -d 'Manage secrets'
complete -c ccs -n $top -a status -d 'Show what this folder can reach'
complete -c ccs -n $top -a update -d 'Update ccs and the image'
complete -c ccs -n $top -a help -d 'Show help'

complete -c ccs -n $session -l allow -x -d 'Allow a domain for this run'
complete -c ccs -n $session -l port -x -d 'Open a host port for this run'
complete -c ccs -n $session -l skip-permissions -d 'Never ask for permission'
complete -c ccs -n $session -l open-network -d 'Allow every public host'

complete -c ccs -n '__fish_seen_subcommand_from allow port; and not __fish_seen_subcommand_from manager' -l global -d 'For every project'
complete -c ccs -n '__fish_seen_subcommand_from allow port' -l remove -d 'Remove instead of add'
complete -c ccs -n '__fish_seen_subcommand_from allow; and not __fish_seen_subcommand_from manager; and __fish_contains_opt remove' -a '(ccs _complete allow)'
complete -c ccs -n '__fish_seen_subcommand_from port; and __fish_contains_opt remove' -a '(ccs _complete port)'

complete -c ccs -n '__fish_seen_subcommand_from secret; and not __fish_seen_subcommand_from set list rm' -a set -d 'Save a secret'
complete -c ccs -n '__fish_seen_subcommand_from secret; and not __fish_seen_subcommand_from set list rm' -a list -d 'List secret names'
complete -c ccs -n '__fish_seen_subcommand_from secret; and not __fish_seen_subcommand_from set list rm' -a rm -d 'Delete a secret'
complete -c ccs -n '__fish_seen_subcommand_from secret; and __fish_seen_subcommand_from rm' -a '(ccs _complete secret)'
complete -c ccs -n '__fish_seen_subcommand_from secret; and __fish_seen_subcommand_from set rm' -l project -d 'Only this project'

complete -c ccs -n '__fish_seen_subcommand_from package; and not __fish_seen_subcommand_from add clear' -a add -d 'Add Debian packages'
complete -c ccs -n '__fish_seen_subcommand_from package; and not __fish_seen_subcommand_from add clear' -a clear -d 'Remove all of them'

complete -c ccs -n '__fish_seen_subcommand_from update' -l full -d 'Also refresh Debian packages'

set -l manager "__fish_seen_subcommand_from manager"
set -l actions create setup start stop restart attach shell allow logs list status secret remove dashboard
complete -c ccs -n "$manager; and not __fish_seen_subcommand_from $actions" -a "$actions"
complete -c ccs -n "$manager; and __fish_seen_subcommand_from setup start stop restart attach shell allow logs status secret remove; and not string match -q -- '--host*' (commandline -opc)" -a '(ccs _complete manager)'
complete -c ccs -n "$manager; and not __fish_seen_subcommand_from $actions" -l host -x -a '(__fish_print_hostnames)' -d 'On another computer, over SSH'
complete -c ccs -n "$manager; and __fish_seen_subcommand_from create" -l project -x -d 'OWNER/REPO on GitHub'
complete -c ccs -n "$manager; and __fish_seen_subcommand_from create" -l no-telegram -d 'Without a Telegram bot'
complete -c ccs -n "$manager; and __fish_seen_subcommand_from create" -l workers -x -d 'How many run at once'
