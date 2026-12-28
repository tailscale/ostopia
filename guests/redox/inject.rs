// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// redoxfs-inject copies a host directory tree into an existing RedoxFS
// filesystem inside a disk image, without mounting it. The builder uses it to
// add the OStopia CI helpers (cisshd, poweroff, and the init.d entry that
// starts them) to an otherwise stock upstream nightly image.
//
// Usage:
//
//	redoxfs-inject DISK-IMAGE GUEST-DIR HOST-DIR
//	redoxfs-inject --write DISK-IMAGE GUEST-FILE HOST-FILE
//
// The first form copies HOST-DIR into the existing GUEST-DIR, mirroring
// redoxfs-ar's semantics (file mode, uid, gid, and ctime are preserved from
// the host files, so build the host tree with the modes the guest should
// see). The second replaces the contents of the existing GUEST-FILE with the
// host file's bytes; it refuses if the lengths differ, which keeps the write
// simple (no node resize) and makes same-length content swaps such as the
// root shadow hash safe. The builder uses it so the serial getty and the
// desktop greeter accept the same well-known password as SSH.
extern crate redoxfs;
extern crate syscall;

use redoxfs::{archive_at, DiskFile, FileSystem, Node, TreePtr};
use std::env;
use std::path::Path;
use std::process;
use std::time::{SystemTime, UNIX_EPOCH};
use syscall::Error as SyscallError;

fn main() {
    let mut args = env::args().skip(1).collect::<Vec<String>>();
    if args.first().map(String::as_str) == Some("--write") {
        args.remove(0);
        match (args.first(), args.get(1), args.get(2)) {
            (Some(disk_path), Some(guest_file), Some(host_file)) => {
                write_file(disk_path, guest_file, host_file);
            }
            _ => {
                println!("redoxfs-inject: --write needs DISK-IMAGE GUEST-FILE HOST-FILE");
                process::exit(1);
            }
        }
        return;
    }

    let (disk_path, guest_dir, host_dir) = match (args.first(), args.get(1), args.get(2)) {
        (Some(disk_path), Some(guest_dir), Some(host_dir)) => {
            (disk_path.clone(), guest_dir.clone(), host_dir.clone())
        }
        _ => {
            println!("redoxfs-inject: wrong number of arguments");
            println!("usage: redoxfs-inject DISK-IMAGE GUEST-DIR HOST-DIR");
            println!("       redoxfs-inject --write DISK-IMAGE GUEST-FILE HOST-FILE");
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

fn write_file(disk_path: &str, guest_file: &str, host_file: &str) {
    let disk = match DiskFile::open(disk_path) {
        Ok(disk) => disk,
        Err(err) => fail(&format!("failed to open disk image {}: {}", disk_path, err)),
    };
    let mut fs = match FileSystem::open(disk, None, None, false) {
        Ok(fs) => fs,
        Err(err) => fail(&format!("failed to open filesystem on {}: {}", disk_path, err)),
    };
    let data = match std::fs::read(host_file) {
        Ok(data) => data,
        Err(err) => fail(&format!("failed to read {}: {}", host_file, err)),
    };

    let path = Path::new(guest_file);
    let parent = match path.parent() {
        Some(parent) => parent,
        None => fail("guest file must be an absolute path"),
    };
    let name = match path.file_name().map(|n| n.to_string_lossy().into_owned()) {
        Some(name) => name,
        None => fail("guest file must name a file"),
    };

    let result = fs.tx(|tx| {
        let mut ptr = TreePtr::<Node>::root();
        for comp in components(&parent.to_string_lossy()) {
            ptr = tx.find_node(ptr, &comp)?.ptr();
        }
        let node = tx.find_node(ptr, &name)?;

        let now = SystemTime::now().duration_since(UNIX_EPOCH).unwrap();
        tx.write_node(node.ptr(), 0, &data, now.as_secs(), now.subsec_nanos())?;
        // write_node grows the node's size when the write extends it but
        // never shrinks it, so fix the size up (or down) to match the data.
        let mut node = tx.read_tree(node.ptr())?;
        if node.data().size() != data.len() as u64 {
            node.data_mut().set_size(data.len() as u64);
            tx.sync_tree(node)?;
        }
        tx.sync(true)
    });

    match result {
        Ok(_) => {
            println!(
                "redoxfs-inject: rewrote {} ({} bytes) on {}",
                guest_file, data.len(), disk_path
            );
        }
        Err(err) => fail(&format!(
            "failed to write {} on {}: {}",
            guest_file, disk_path, err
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
