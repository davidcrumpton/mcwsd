# Rich test system

The live test system in `tests/` works great but I need a unified test harness (in a single file) to run tests against, including the legacy test suite.


## Current testing

Is very manual and inconsistent. It is done on two hosts, The PurpleMac (ARM64) and the Linux host `bbgamer`.  Each host has a `~/start-test-mcwsd` file with hints of what to do and it can be deleted when a final soluton is ready.  Basically there are two tests modes: Fixed Daemons on servers and home directory daemons on local accounts.

### Fixed Daemons

Live on virtual hosts.  Each host is running a different OS and OS version.  All hosts support sudo all or doas all so we can stop and start the daemons as root and mess with the test files as normal users.  The list of hosts is:

```text
192.168.122.58 netbsd
192.168.122.88 openwsd
192.168.122.97 illumos openindiana
192.168.122.151 vnetbsd
192.168.122.250 freebsd
```


## The unified test system

Needs:

1. Run ALL tests with a forge URL
2. Run ALL tests without a forge URL


### The test code

The code has all needed feature except it doesn't commit and PR.  Note that the fixed daemon hosts have forge settings and have a need for the forge URL to be from a forge they are connected to.

### Randomization

I like the non fixed daemons to support some random options like scoped/strict token settings.

## Special 

ProxMox requires the ProxMox token loaded.

## Code distribution and configuraton

The fixed hosts need the code and plugins installed.  They need to be updated via automation.  Ansible is okay to use but options for delivery and automation need to be thought out.  If Ansible is too complex and something simpler is available that works better please suggest.  I would like to avoid shell script automation if possible.

## Instructions for AI model

You must analyze this whole system first given the above.  NO CODE CHANGES!  You may ask me questions if needed.  I am looking for a push button test run.

You must use 'ssh bbgamer "ssh illumos sudo/doas ..."' example to just from here to the fixed hosts.  You must test sudo/doas to see what you have.  Most systems use sudo.

