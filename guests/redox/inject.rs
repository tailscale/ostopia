// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// redoxfs-inject copies a host directory tree into an existing RedoxFS
// filesystem inside a disk image, without mounting it. The builder uses it to
// add the OStopia CI helpers (cisshd, poweroff, and the init.d entry that
// starts them) to an otherwise stock upstream nightly image.
//
// Usage: redoxfs-inject DISK-IMAGE GUEST-DIR HOST-DIR
//
// GUEST-DIR must already exist in the image; its contents are left in place
// and HOST-DIR is copied into it, mirroring redoxfs-ar's semantics (file
// mode, uid, gid, and ctime are preserved from the host files, so build the
// host tree with the modes the guest should see).
extern crate redoxfs;
extern crate syscall;

use redoxfs::{archive_at, DiskFile, FileSystem, Node, TreePtr};
use std::env;
use std::path::Path;
use std::process;
use syscall::Error as SyscallError;

fn main() {
    let mut args = env::args().skip(1);
    let (disk_path, guest_dir, host_dir) = match (args.next(), args.next(), args.next()) {
        (Some(disk_path), Some(guest_dir), Some(host_dir)) => (disk_path, guest_dir, host_dir),
        _ => {
            println!("redoxfs-inject: wrong number of arguments");
            println!("usage: redoxfs-inject DISK-IMAGE GUEST-DIR HOST-DIR");
            process::exit(1);
        }
    };

    let disk = match DiskFile::open(&disk_path) {
        Ok(disk) => disk,
        Err(err) => fail(&format!("failed to open disk image {}: {}", disk_path, err)),
    };

    // Open read-write without running the allocator cleanup pass, so the
    // filesystem keeps its size and the guest later sees only the new files.
    let mut fs = match FileSystem::open(disk, None, None, false) {
        Ok(fs) => fs,
        Err(err) => fail(&format!("failed to open filesystem on {}: {}", disk_path, err)),
    };

    let result = fs.tx(|tx| {
        // Walk from the filesystem root to the target guest directory.
        let mut ptr = TreePtr::<Node>::root();
        for comp in components(&guest_dir) {
            ptr = tx.find_node(ptr, &comp)?.ptr();
        }

        archive_at(tx, &host_dir, ptr)
            .map_err(|err| SyscallError::new(err.raw_os_error().unwrap_or(-1)))?;

        // Squash the allocation log the same way redoxfs-ar does.
        tx.sync(true)
    });

    match result {
        Ok(_) => {
            println!(
                "redoxfs-inject: copied {} into {} on {}",
                host_dir, guest_dir, disk_path
            );
        }
        Err(err) => fail(&format!(
            "failed to inject {} into {}: {}",
            host_dir, guest_dir, err
        )),
    }
}

// components splits a guest path like /usr/lib/init.d into usr, lib, init.d.
fn components(path: &str) -> Vec<String> {
    Path::new(path)
        .components()
        .map(|c| c.as_os_str().to_string_lossy().into_owned())
        .filter(|c| c != "/")
        .collect()
}

fn fail(msg: &str) -> ! {
    println!("redoxfs-inject: {}", msg);
    process::exit(1)
}
